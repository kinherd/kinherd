// SPDX-License-Identifier: Apache-2.0

package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/jsonobj"
	"kinherd.dev/hub/server/internal/recipe"
	"kinherd.dev/hub/server/internal/signing"
	"kinherd.dev/hub/server/internal/store"
)

// Provision requests (docs/PROVISION.md), phase 1: inside one trusted group. The same JSON API is served on
// /v1/... (an account's bearer key) and on /account/api/... (the account session, X-CSRF-Token on every change).

// Event types of the outbox (docs/SERVER.md, "Events and webhooks"); the account events use the same names with
// dashes (provision-requested, …).
const (
	EventProvisionRequested = store.EventProvisionRequested
	EventProvisionClosed    = store.EventProvisionClosed
	EventProvisionOptin     = store.EventProvisionOptin
	EventProvisionWithdrawn = store.EventProvisionWithdrawn
)

type provisionData = store.ProvisionEventData

// maxProvisionBody bounds a provision API body.
const maxProvisionBody = 16 << 10

func (s *Server) provisionEnabled() bool { return s.groupsEnabled() && s.cfg.Groups.Provision }

var (
	provGroupRe   = regexp.MustCompile(`^/groups/([0-9]{1,18})/provision-requests$`)
	provRequestRe = regexp.MustCompile(`^/provision-requests/([0-9]{1,18})(/close|/optins|/optins/([0-9]{1,18}))?$`)
)

// isProvisionPath: rest (the path after /v1 or /account/api) is one of the provision endpoints.
func isProvisionPath(rest string) bool {
	return provGroupRe.MatchString(rest) || provRequestRe.MatchString(rest)
}

// provisionCall is one API call, independent of how it was authenticated.
type provisionCall struct {
	owner  int64
	handle string
	method string
	rest   string
	body   []byte
	ip     string // as stored (hosted mode: the network)
}

// provisionResult is the answer: a JSON body, or an error message.
type provisionResult struct {
	status int
	body   any
	err    string
}

func provFail(status int, msg string) provisionResult {
	return provisionResult{status: status, err: msg}
}

// provStoreErr maps a store error to its status.
func provStoreErr(err error) provisionResult {
	switch {
	case errors.Is(err, store.ErrNoGroup), errors.Is(err, store.ErrNoProvisionRequest), errors.Is(err, store.ErrNoOptin):
		return provFail(http.StatusNotFound, err.Error())
	case errors.Is(err, store.ErrNotRequester), errors.Is(err, store.ErrNotCloser), errors.Is(err, store.ErrOptinNotYourNode):
		return provFail(http.StatusForbidden, err.Error())
	case errors.Is(err, store.ErrProvisionLimit), errors.Is(err, store.ErrOptinExists), errors.Is(err, store.ErrProvisionNotOpen):
		return provFail(http.StatusConflict, err.Error())
	}
	return provFail(http.StatusBadRequest, err.Error())
}

// provisionEvent writes the account event and the outbox event of one change.
// actor "system" when ip is "" (the hub itself: expiry, revocation).
func (s *Server) provisionEvent(owner int64, typ, ip string, d provisionData) {
	actor := "account"
	if ip == "" {
		actor = "system"
	}
	if err := s.st.LogAccountEvent(owner, actor, strings.ReplaceAll(typ, ".", "-"), ip, store.ProvisionEventDetail(d)); err != nil {
		slog.Error("account event", "event", typ, "err", err)
	}
	s.emit("", typ, owner, d)
}

// nudgeEvents wakes the event deliverer after the store wrote events itself (automatic withdrawals).
func (s *Server) nudgeEvents() {
	if s.events != nil {
		s.events.nudge()
	}
}

// provisionRevoked: request p's recipe version, its signer or a package it names is revoked now.
func (s *Server) provisionRevoked(p store.ProvisionRequest) bool {
	if s.recipeRevoked(p.RecipeID, p.RecipeVersion) {
		return true
	}
	// read the store, not the caches: this also runs while the server is being built (refreshRevocations)
	if rows, err := s.st.RecipeVersions(p.RecipeID); err == nil {
		for _, r := range rows {
			if r.Version == p.RecipeVersion && s.keyRevoked(r.KeyID) {
				return true
			}
		}
	}
	for _, m := range p.Models {
		i := strings.LastIndex(m, "@")
		if i <= 0 {
			continue
		}
		id, version := m[:i], m[i+1:]
		sha := "" // not stored (or no package store yet): any entry for id@version counts (fail closed)
		if s.pkgs != nil {
			sha, _ = s.storeManifest(id, version)
		}
		if s.revokedBy(id, version, sha) > 0 {
			return true
		}
	}
	return false
}

// closeIfRevoked closes open request p when provisionRevoked (reason "revoked", opt-ins withdrawn) and returns it
// as it is now.
func (s *Server) closeIfRevoked(p store.ProvisionRequest, now time.Time) store.ProvisionRequest {
	if p.Status != store.ProvisionOpen || !s.provisionRevoked(p) {
		return p
	}
	c, err := s.st.CloseRevokedProvision(p.ID, now)
	if err != nil {
		if !errors.Is(err, store.ErrProvisionNotOpen) {
			slog.Warn("closing a revoked provision request failed", "request", p.ID, "err", err)
		}
		if again, err := s.st.ProvisionRequestFor(p.Requester, p.ID, now); err == nil {
			return again
		}
		return p
	}
	slog.Info("provision request closed: revoked", "request", p.ID, "recipe", p.RecipeID, "version", p.RecipeVersion)
	s.provisionEvent(p.Requester, EventProvisionClosed, "", provisionData{Request: p.ID, Group: p.Group, Reason: store.ReasonRevoked})
	s.nudgeEvents()
	return c
}

// closeRevokedProvision closes every open request whose recipe or packages are revoked (after a revocation list
// or a trust change is applied).
func (s *Server) closeRevokedProvision() {
	if !s.built.Load() { // New calls it once the package store and the recipes are in place
		return
	}
	now := time.Now()
	open, err := s.st.AllOpenProvisionRequests(now)
	if err != nil {
		slog.Warn("checking provision requests against revocations failed", "err", err)
		return
	}
	for _, p := range open {
		s.closeIfRevoked(p, now)
	}
}

// expireProvision writes the expired state of requests past their validity (their opt-ins are withdrawn) and
// tells each requester. Reads compute the state anyway; this keeps the table and the events right.
func (s *Server) expireProvision(now time.Time) {
	exp, err := s.st.ExpireProvisionRequests(now)
	if err != nil {
		slog.Warn("expiring provision requests failed", "err", err)
		return
	}
	for _, p := range exp {
		s.provisionEvent(p.Requester, EventProvisionClosed, "", provisionData{Request: p.ID, Group: p.Group, Reason: store.ReasonExpired})
	}
	if len(exp) > 0 {
		s.nudgeEvents()
	}
}

// provisionRecipe finds recipe id at version in the hub's store and checks it: valid, signed by a key this hub
// trusts, not revoked. It returns the recipe and the SHA-256 of its canonical JSON (JCS, signature included).
func (s *Server) provisionRecipe(id string, version int) (*recipe.Recipe, string, error) {
	if !recipeIDRe.MatchString(id) || version < 1 {
		return nil, "", errors.New("recipeId and recipeVersion: a recipe stored on this hub")
	}
	rows, err := s.st.RecipeVersions(id)
	if err != nil {
		return nil, "", err
	}
	for _, row := range rows {
		if row.Version != version {
			continue
		}
		doc, err := signing.Decode([]byte(row.Doc))
		m, _ := doc.(map[string]any)
		if err != nil || m == nil {
			return nil, "", errors.New("the stored recipe is unreadable")
		}
		r, err := recipe.FromDoc(m)
		if err != nil {
			return nil, "", errors.New("the stored recipe no longer validates")
		}
		if _, err := s.keys.Verify(r.Doc); err != nil {
			return nil, "", errors.New("the recipe is not signed by a publisher key this hub trusts")
		}
		if s.recipeRevoked(r.ID, r.Version) {
			return nil, "", errors.New("this recipe version is revoked")
		}
		sum := sha256.Sum256(r.Canonical())
		return r, hex.EncodeToString(sum[:]), nil
	}
	return nil, "", errors.New("no recipe " + id + " version " + strconv.Itoa(version) + " on this hub")
}

// provisionMatch is one of the viewer's connected devices that the request's recipe matches.
type provisionMatch struct {
	NodeKeyID int64  `json:"nodeKeyId"`
	Node      string `json:"node"`
}

func (s *Server) provisionMatches(c provisionCall, p store.ProvisionRequest) []provisionMatch {
	out := []provisionMatch{}
	var r *recipe.Recipe
	all, _ := s.recipes()
	for _, x := range all {
		if x.ID == p.RecipeID && x.Version == p.RecipeVersion {
			r = x
		}
	}
	if r == nil {
		return out
	}
	for _, n := range s.nodes.WSNodes() {
		if n.KeyID == 0 || n.Pending() {
			continue
		}
		k, err := s.st.KeyByID(n.KeyID)
		if err != nil || k.Owner != c.owner || k.RevokedAt != nil {
			continue
		}
		if r.Score(fingerprint(n.Device)) >= 0 {
			out = append(out, provisionMatch{NodeKeyID: n.KeyID, Node: shortNameOf(c.handle, n.Name)})
		}
	}
	return out
}

// provisionView is a request with its opt-ins as viewer may see them: counts by state for everyone, the viewer's
// own opt-ins, and every opt-in (with owners and device names) for the requester only.
func (s *Server) provisionView(c provisionCall, p store.ProvisionRequest) (map[string]any, error) {
	list, err := s.st.ProvisionOptins(p.ID)
	if err != nil {
		return nil, err
	}
	mine := []store.ProvisionOptin{}
	for _, x := range list {
		if x.Owner == c.owner {
			x.Node = shortNameOf(c.handle, x.Node)
			mine = append(mine, x)
		}
	}
	out := map[string]any{"request": p, "optins": store.OptinCounts(list), "mine": mine}
	if p.Requester == c.owner {
		for i := range list {
			list[i].Node = shortNameOf(list[i].OwnerName, list[i].Node)
		}
		out["devices"] = list
	}
	return out, nil
}

// provision runs one call.
func (s *Server) provision(c provisionCall) provisionResult {
	now := time.Now()
	s.expireProvision(now)
	if m := provGroupRe.FindStringSubmatch(c.rest); m != nil {
		g, _ := strconv.ParseInt(m[1], 10, 64)
		switch c.method {
		case http.MethodGet:
			return s.provisionList(c, g, now)
		case http.MethodPost:
			return s.provisionCreate(c, g, now)
		}
		return provFail(http.StatusMethodNotAllowed, "use GET or POST")
	}
	m := provRequestRe.FindStringSubmatch(c.rest)
	if m == nil {
		return provFail(http.StatusNotFound, "unknown endpoint")
	}
	id, _ := strconv.ParseInt(m[1], 10, 64)
	switch {
	case m[2] == "" && c.method == http.MethodGet:
		p, err := s.st.ProvisionRequestFor(c.owner, id, now)
		if err != nil {
			return provStoreErr(err)
		}
		p = s.closeIfRevoked(p, now)
		v, err := s.provisionView(c, p)
		if err != nil {
			return provFail(http.StatusInternalServerError, "provision query failed")
		}
		v["matches"] = s.provisionMatches(c, p)
		return provisionResult{status: http.StatusOK, body: v}
	case m[2] == "/close" && c.method == http.MethodPost:
		p, err := s.st.CloseProvisionRequest(c.owner, id, now)
		if err != nil {
			return provStoreErr(err)
		}
		s.provisionEvent(c.owner, EventProvisionClosed, c.ip, provisionData{Request: p.ID, Group: p.Group, Reason: store.ReasonClosed})
		s.nudgeEvents()
		return provisionResult{status: http.StatusOK, body: map[string]any{"request": p}}
	case m[2] == "/optins" && c.method == http.MethodPost:
		var in struct {
			NodeKeyID int64           `json:"nodeKeyId"`
			Limits    json.RawMessage `json:"limits"`
		}
		if err := jsonobj.DecodeStrict(c.body, &in); err != nil {
			return provFail(http.StatusBadRequest, "body: {nodeKeyId, limits}")
		}
		l, err := store.ParseProvisionLimits(in.Limits)
		if err != nil {
			return provFail(http.StatusBadRequest, err.Error())
		}
		p, err := s.st.ProvisionRequestFor(c.owner, id, now)
		if err != nil {
			return provStoreErr(err)
		}
		if p = s.closeIfRevoked(p, now); p.ClosedReason == store.ReasonRevoked {
			return provFail(http.StatusConflict, "this provision request was closed: its recipe or a package it names is revoked")
		}
		x, err := s.st.OptIn(c.owner, id, in.NodeKeyID, l, now)
		if err != nil {
			return provStoreErr(err)
		}
		s.provisionEvent(c.owner, EventProvisionOptin, c.ip, provisionData{Request: id, Group: p.Group, Node: x.NodeKeyID})
		x.Node = shortNameOf(c.handle, x.Node)
		return provisionResult{status: http.StatusCreated, body: map[string]any{"optin": x}}
	case m[3] != "" && (c.method == http.MethodPatch || c.method == http.MethodDelete):
		key, _ := strconv.ParseInt(m[3], 10, 64)
		var x store.ProvisionOptin
		var err error
		if c.method == http.MethodPatch {
			var in struct {
				Limits json.RawMessage `json:"limits"`
			}
			if err := jsonobj.DecodeStrict(c.body, &in); err != nil {
				return provFail(http.StatusBadRequest, "body: {limits}")
			}
			l, err := store.ParseProvisionLimits(in.Limits)
			if err != nil {
				return provFail(http.StatusBadRequest, err.Error())
			}
			x, err = s.st.UpdateOptinLimits(c.owner, id, key, l, now)
			if err != nil {
				return provStoreErr(err)
			}
		} else {
			if x, err = s.st.WithdrawOptin(c.owner, id, key, now); err != nil {
				return provStoreErr(err)
			}
			p, _ := s.st.ProvisionRequestFor(c.owner, id, now)
			s.provisionEvent(c.owner, EventProvisionWithdrawn, c.ip, provisionData{Request: id, Group: p.Group, Node: key, Reason: store.ReasonWithdrawn})
		}
		x.Node = shortNameOf(c.handle, x.Node)
		return provisionResult{status: http.StatusOK, body: map[string]any{"optin": x}}
	}
	return provFail(http.StatusMethodNotAllowed, "method not allowed here")
}

func (s *Server) provisionList(c provisionCall, g int64, now time.Time) provisionResult {
	list, err := s.st.OpenProvisionRequests(c.owner, g, now)
	if err != nil {
		return provStoreErr(err)
	}
	out := make([]map[string]any, 0, len(list))
	for _, p := range list {
		if p = s.closeIfRevoked(p, now); p.Status != store.ProvisionOpen {
			continue
		}
		v, err := s.provisionView(c, p)
		if err != nil {
			return provFail(http.StatusInternalServerError, "provision query failed")
		}
		v["matches"] = s.provisionMatches(c, p)
		out = append(out, v)
	}
	return provisionResult{status: http.StatusOK, body: map[string]any{"requests": out}}
}

func (s *Server) provisionCreate(c provisionCall, g int64, now time.Time) provisionResult {
	var in struct {
		RecipeID      string `json:"recipeId"`
		RecipeVersion int    `json:"recipeVersion"`
		Capacity      *struct {
			Nodes  int     `json:"nodes"`
			MinTPS float64 `json:"minTps"`
		} `json:"capacity"`
		PrivacyClass   string    `json:"privacyClass"`
		CreditsOffered int64     `json:"creditsOffered"`
		ValidUntil     time.Time `json:"validUntil"`
		Note           string    `json:"note"`
	}
	if err := jsonobj.DecodeStrict(c.body, &in); err != nil {
		return provFail(http.StatusBadRequest, "body: {recipeId, recipeVersion, capacity: {nodes, minTps}, privacyClass, creditsOffered, validUntil, note}")
	}
	// the group checks come first, so a member learns nothing about recipes and an outsider nothing at all
	gr, err := s.st.GroupFor(c.owner, g)
	if err != nil || (gr.Owner != c.owner && gr.MyStatus != store.MemberActive) {
		return provFail(http.StatusNotFound, store.ErrNoGroup.Error())
	}
	if gr.Owner != c.owner {
		return provFail(http.StatusForbidden, store.ErrNotRequester.Error())
	}
	if in.ValidUntil.IsZero() {
		return provFail(http.StatusBadRequest, "validUntil: required (RFC 3339, at most 30 days from now)")
	}
	nodes, minTPS := 1, 0.0
	if in.Capacity != nil {
		nodes, minTPS = in.Capacity.Nodes, in.Capacity.MinTPS
	}
	r, digest, err := s.provisionRecipe(in.RecipeID, in.RecipeVersion)
	if err != nil {
		return provFail(http.StatusBadRequest, err.Error())
	}
	models := make([]string, 0, len(r.Models))
	for _, m := range r.Models {
		models = append(models, m.ID+"@"+string(m.Version))
	}
	if s.provisionRevoked(store.ProvisionRequest{RecipeID: r.ID, RecipeVersion: r.Version, Models: models}) {
		return provFail(http.StatusBadRequest, "a package this recipe names is revoked")
	}
	p, err := s.st.CreateProvisionRequest(store.NewProvisionRequest{Group: g, Requester: c.owner, RecipeID: r.ID, RecipeVersion: r.Version,
		RecipeSHA256: digest, Models: models, CapacityNodes: nodes, CapacityMinTPS: minTPS, PrivacyClass: in.PrivacyClass,
		CreditsOffered: in.CreditsOffered, Note: in.Note, ValidUntil: in.ValidUntil}, now)
	if err != nil {
		return provStoreErr(err)
	}
	s.provisionEvent(c.owner, EventProvisionRequested, c.ip, provisionData{Request: p.ID, Group: p.Group})
	return provisionResult{status: http.StatusCreated, body: map[string]any{"id": p.ID, "recipeSha256": p.RecipeSHA256, "request": p}}
}

// provisionAPI serves /v1/groups/{g}/provision-requests and /v1/provision-requests/… for an account's key.
func (s *Server) provisionAPI(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	if !s.provisionEnabled() {
		apierr.Write(w, apierr.NotFound, "unknown endpoint "+trunc(r.URL.Path, 80))
		return
	}
	u, err := s.st.UserByOwner(p.Owner)
	if p.Kind != store.KindClient || err != nil || u.Status != store.UserActive {
		apierr.Write(w, apierr.Forbidden, "provision requests need a client key of an account")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxProvisionBody+1))
	if err != nil || len(body) > maxProvisionBody {
		apierr.Write(w, apierr.PayloadTooLarge, "body too large")
		return
	}
	res := s.provision(provisionCall{owner: u.Owner, handle: u.Handle, method: r.Method, rest: strings.TrimPrefix(strings.TrimSuffix(r.URL.Path, "/"), "/v1"),
		body: body, ip: s.storedIP(info(r).ip)})
	if res.err != "" {
		code := map[int]apierr.Code{400: apierr.BadRequest, 403: apierr.Forbidden, 404: apierr.NotFound, 405: apierr.MethodNotAllowed,
			409: apierr.Conflict}[res.status]
		if code.Status == 0 {
			code = apierr.Internal
		}
		apierr.Write(w, code, res.err)
		return
	}
	writeJSON(w, res.status, res.body)
}

// provisionAPI serves the same API on /account/api/… for the signed-in account. Every change needs the session's
// X-CSRF-Token and an Origin naming this hub (route checks POSTs; PATCH and DELETE are checked here).
func (a *accounts) provisionAPI(w http.ResponseWriter, r *http.Request, path string, sess store.AccountSession, u store.User) {
	if !a.s.provisionEnabled() {
		jsonError(w, http.StatusNotFound, "not found")
		return
	}
	if r.Method != http.MethodGet {
		if !a.originOK(r) || r.Header.Get("Origin") == "" || !tokenOK(r.Header.Get("X-CSRF-Token"), sess.CSRF) {
			jsonError(w, http.StatusForbidden, "refused: reload the page and try again")
			return
		}
		if a.limited(w, "acct-provision|"+strconv.FormatInt(u.ID, 10), 60, time.Hour) {
			return
		}
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxProvisionBody+1))
	if err != nil || len(body) > maxProvisionBody {
		jsonError(w, http.StatusRequestEntityTooLarge, "body too large")
		return
	}
	res := a.s.provision(provisionCall{owner: u.Owner, handle: u.Handle, method: r.Method, rest: strings.TrimPrefix(path, "/account/api"),
		body: body, ip: a.s.storedIP(info(r).ip)})
	if res.err != "" {
		jsonError(w, res.status, res.err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(res.status)
	_ = json.NewEncoder(w).Encode(res.body)
}
