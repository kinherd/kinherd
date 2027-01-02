// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/jsonobj"
	"kinherd.dev/hub/server/internal/nodes"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/sealing"
)

var modelPath = regexp.MustCompile(`^/v1/models/([a-z0-9][a-z0-9._-]{0,63})(/run)?/?$`)

// Paths a node key may use; everything else is for client keys.
var nodePaths = map[string]bool{"/v1/nodes/connect": true, nodes.RegisterPath: true, nodeUnpairPath: true, "/v1/registry/results": true, "/v1/recipes/match": true,
	"/v1/packages": true, "/v1/publishers": true, "/v1/trust": true, "/v1/revocations": true, "/v1/listings": true, "/v1/wallet": true, "/v1/earnings": true, "/v1/spend": true}

func nodePath(path string) bool {
	if _, _, ok := nodeDevicePath(path); ok { // its own probe and estimate (the handler checks the name)
		return true
	}
	return nodePaths[strings.TrimSuffix(path, "/")] || strings.HasPrefix(path, "/v1/packages/")
}

var nodeDeviceRe = regexp.MustCompile(`^/v1/nodes/([A-Za-z0-9][A-Za-z0-9._-]{0,63})/(probe|estimate)/?$`)

// nodeDevicePath matches /v1/nodes/{name}/probe and /v1/nodes/{name}/estimate.
func nodeDevicePath(path string) (name, what string, ok bool) {
	m := nodeDeviceRe.FindStringSubmatch(path)
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

func notAllowed(w http.ResponseWriter, allow string, openai bool) {
	w.Header().Set("Allow", allow)
	if openai {
		apierr.WriteOpenAI(w, apierr.MethodNotAllowed, "use "+allow)
		return
	}
	apierr.Write(w, apierr.MethodNotAllowed, "use "+allow)
}

// noModel is the one message for a model that does not exist and one this key may not use, so keys cannot probe what
// exists.
func noModel(id string) string {
	return fmt.Sprintf("no model %q available to this token; list the models this key can use with GET /v1/models", id)
}

// api authenticates and dispatches every /v1, /openai/v1, /anthropic/v1, /health and /metrics request.
func (s *Server) api(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	openai := strings.HasPrefix(path, "/openai/")
	messagesAPI := strings.HasPrefix(path, "/anthropic/")
	fail := apierr.Write
	if openai {
		fail = apierr.WriteOpenAI
	}
	if messagesAPI {
		fail = apierr.WriteAnthropic
	}
	known := path == "/health" || path == "/metrics" || strings.HasPrefix(path, "/v1/") || openai || messagesAPI
	if !known {
		fail(w, apierr.NotFound, "unknown endpoint "+trunc(path, 80))
		return
	}
	ri := info(r)
	switch path { // no key: the one-time pairing code / device code is the credential
	case "/v1/nodes/pair":
		s.nodePair(w, r)
		return
	case "/v1/nodes/pair/device":
		s.nodePairDevice(w, r)
		return
	case "/v1/nodes/pair/device/token":
		s.nodePairDeviceToken(w, r)
		return
	case "/v1/estimate": // "check my device": no key, rate limited per IP (probes.go)
		s.estimateAPI(w, r)
		return
	}
	token := auth.Bearer(r.Header.Get("Authorization"))
	if token == "" && messagesAPI { // Messages API clients (ANTHROPIC_API_KEY) send x-api-key
		token = strings.TrimSpace(r.Header.Get("X-Api-Key"))
	}
	p := s.auth.Authenticate(token)
	if p != nil && (p.Kind == auth.KindAdmin || p.Kind == auth.KindOperator) && !s.adminFrom(ri.ip) {
		p = nil // admin.allowFrom: from anywhere else the key works like a wrong one
	}
	if p == nil {
		w.Header().Set("WWW-Authenticate", "Bearer")
		fail(w, apierr.Unauthorized, "missing or invalid bearer token")
		return
	}
	ri.principal = p
	if p.Kind == auth.KindOperator && !auth.OperatorAllows(p.Scopes, r.Method, path) {
		fail(w, apierr.Forbidden, "this operator key's scopes do not allow "+r.Method+" "+trunc(path, 80))
		return
	}
	if s.cfg.Hosted && (openai || messagesAPI) { // hosted.go: the hub would read and translate the payload
		s.st.RecordRefused(p.Name, p.Owner, time.Now()) // Admit has not counted it
		refuseUnsealed(w, fail, "the plaintext "+map[bool]string{true: "OpenAI", false: "Anthropic"}[openai]+"-compatible API is off")
		return
	}
	if d := s.auth.Admit(p); d != nil {
		s.capReached(p, d)
		apierr.RetryAfter(w, d.RetryAfter)
		fail(w, d.Code, d.Message)
		return
	}
	done, d := s.auth.Enter(p) // the account's cap of requests in flight (auth/caps.go)
	if d != nil {
		s.capReached(p, d)
		apierr.RetryAfter(w, d.RetryAfter)
		fail(w, d.Code, d.Message)
		return
	}
	defer done()
	hop, ok := parseHop(r.Header.Get("X-Gateway-Hop"))
	if !ok {
		fail(w, apierr.BadRequest, "X-Gateway-Hop must be a small non-negative integer")
		return
	}
	if hop > 1 {
		fail(w, apierr.LoopDetected, fmt.Sprintf("request already forwarded %d times; at most 1 hop is allowed", hop))
		return
	}
	if msg := parseBuyerHeaders(r, ri); msg != "" {
		fail(w, apierr.BadRequest, msg)
		return
	}
	pending := false
	approved := func() (bool, error) {
		st, err := s.st.ApprovalStatus(p.KeyID)
		return err == nil && st == store.ApprovalApproved, err
	}
	if p.Kind == "node" {
		ok, err := approved()
		if err != nil { // fail closed: never treat an unreadable approval as approved
			apierr.RetryAfter(w, 5)
			fail(w, apierr.Unavailable, "could not check this node's approval; try again")
			return
		}
		pending = !ok
	}
	switch {
	case pending && path != "/v1/nodes/connect" && path != nodeUnpairPath: // a pending node may still withdraw itself
		fail(w, apierr.NodePending, "this node is waiting for an admin to approve it (dashboard → Nodes); it may only connect")
		return
	case p.Kind == "node" && !nodePath(path):
		fail(w, apierr.Forbidden, "node keys may only connect their node (GET /v1/nodes/connect), register it (POST "+nodes.RegisterPath+
			") or unpair it (POST "+nodeUnpairPath+"), read its probe and estimate (GET /v1/nodes/{name}/probe and /estimate), submit registry results (POST /v1/registry/results), "+
			"match recipes (GET /v1/recipes/match), fetch packages (GET /v1/packages), read the trusted publishers, the trust updates and the revocation lists (GET /v1/publishers, /v1/trust, /v1/revocations) "+
			"and read or set their owner's marketplace data (/v1/listings, /v1/wallet, /v1/earnings, /v1/spend)")
		return
	case p.Kind == "client" && (path == "/v1/recipes/match" || path == "/v1/packages" || strings.HasPrefix(path, "/v1/packages/")):
		fail(w, apierr.Forbidden, "recipes and packages are for node keys (and the admin key)")
		return
	case p.Kind != "node" && (path == "/v1/nodes/connect" || path == nodes.RegisterPath):
		fail(w, apierr.Forbidden, `only node keys (kind "node") may connect or register nodes`)
		return
	case strings.HasPrefix(path, "/v1/admin/") && p.Kind != auth.KindAdmin && p.Kind != auth.KindOperator: // operator: OperatorAllows above
		fail(w, apierr.Forbidden, "admin key required")
		return
	}
	if openai {
		if sealing.IsContentType(r.Header.Get("Content-Type")) { // E2E sealing is for the native run API only (docs/E2E.md §6)
			apierr.WriteOpenAI(w, apierr.UnsupportedMediaType, "sealed bodies are accepted on POST /v1/models/{id}/run only")
			return
		}
		s.openAI(w, r, p)
		return
	}
	if messagesAPI {
		if sealing.IsContentType(r.Header.Get("Content-Type")) { // the hub would have to read the body to translate it (docs/E2E.md §6)
			apierr.WriteAnthropic(w, apierr.UnsupportedMediaType, "sealed bodies are accepted on POST /v1/models/{id}/run only")
			return
		}
		s.messagesAPI(w, r, p) // messages.go
		return
	}
	get, post := r.Method == http.MethodGet, r.Method == http.MethodPost
	switch path {
	case "/health":
		if !get {
			notAllowed(w, "GET", false)
			return
		}
		s.health(w)
		return
	case "/metrics":
		if s.cfg.MetricsAddr != "" {
			apierr.Write(w, apierr.NotFound, "metrics are served on the separate metrics listener")
			return
		}
		if !get {
			notAllowed(w, "GET", false)
			return
		}
		if p.Kind != auth.KindAdmin {
			apierr.Write(w, apierr.Forbidden, "metrics on the public listener need the admin key (use the separate METRICS_ADDR listener)")
			return
		}
		s.writeMetrics(w)
		return
	case "/v1/models", "/v1/models/":
		if !get {
			notAllowed(w, "GET", false)
			return
		}
		s.listModels(w, p)
		return
	case "/v1/embed":
		if !post {
			notAllowed(w, "POST", false)
			return
		}
		id := s.defaultEmbeddingModel(p)
		if id == "" {
			apierr.Write(w, apierr.Unavailable, "no embedding model available")
			return
		}
		s.runModel(w, r, p, id, true)
		return
	case "/v1/nodes", "/v1/nodes/", "/v1/peers", "/v1/peers/":
		if !get {
			notAllowed(w, "GET", false)
			return
		}
		s.listNodes(w, path, p)
		return
	case "/v1/nodes/refresh", "/v1/peers/refresh":
		if !post {
			notAllowed(w, "POST", false)
			return
		}
		s.listNodes(w, path, p)
		return
	case nodes.RegisterPath:
		if !post {
			notAllowed(w, "POST", false)
			return
		}
		s.registerNode(w, r, p)
		return
	case nodeUnpairPath:
		s.nodeUnpair(w, r, p) // pairing.go
		return
	case "/v1/nodes/connect":
		if !get {
			notAllowed(w, "GET", false)
			return
		}
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			apierr.Write(w, apierr.BadRequest, "WebSocket upgrade required (see docs/NODE_PROTOCOL.md)")
			return
		}
		ri.node = p.Name
		s.nodes.ServeWS(s.ctx, w, r, p.Name, p.KeyID, ri.ip, nodes.WSConfig{HeartbeatSec: s.cfg.Nodes.HeartbeatSec,
			Ping: time.Duration(s.cfg.Nodes.PingSec) * time.Second, Pending: pending, Approved: approved, KeyState: s.keyActive, LAN: ri.lan})
		return
	case "/v1/registry", "/v1/registry/":
		if !get {
			notAllowed(w, "GET", false)
			return
		}
		s.registryList(w, r, p)
		return
	case "/v1/registry/devices":
		if !get {
			notAllowed(w, "GET", false)
			return
		}
		list := s.st.Devices // the admin key sees every row; other keys like GET /v1/registry
		if p.Kind != auth.KindAdmin {
			list = func() ([]store.Device, error) { return s.st.DevicesFor(p.Owner) }
		}
		d, err := list()
		if err != nil {
			apierr.Write(w, apierr.Internal, "registry query failed")
			return
		}
		writeJSON(w, 200, map[string]any{"devices": d})
		return
	case "/v1/registry/models":
		if !get {
			notAllowed(w, "GET", false)
			return
		}
		list := s.st.Models
		if p.Kind != auth.KindAdmin {
			list = func() ([]store.ModelEntry, error) { return s.st.ModelsFor(p.Owner) }
		}
		m, err := list()
		if err != nil {
			apierr.Write(w, apierr.Internal, "registry query failed")
			return
		}
		writeJSON(w, 200, map[string]any{"models": m})
		return
	case "/v1/registry/results":
		if !post {
			notAllowed(w, "POST", false)
			return
		}
		if p.Kind == "client" {
			apierr.Write(w, apierr.Forbidden, "only the admin key or node keys may submit registry results")
			return
		}
		s.registrySubmit(w, r, p)
		return
	case "/v1/route":
		s.routeAPI(w, r, p)
		return
	case "/v1/sealing/keys":
		s.sealingKeysAPI(w, r, p) // sealed.go
		return
	case "/v1/listings", "/v1/wallet", "/v1/earnings", "/v1/spend":
		s.marketAPI(w, r, p, path)
		return
	case "/v1/credits", "/v1/credits/history", "/v1/credits/daily", "/v1/credits/reports", "/v1/credits/stop":
		s.creditsAPI(w, r, p, path) // credits_api.go
		return
	case "/v1/teams", "/v1/budget":
		s.ownerBudgetAPI(w, r, p, path) // limits.go
		return
	}
	if isProvisionPath(strings.TrimPrefix(strings.TrimSuffix(path, "/"), "/v1")) { // provision.go
		s.provisionAPI(w, r, p)
		return
	}
	if name, what, ok := nodeDevicePath(path); ok {
		s.nodeDeviceAPI(w, r, p, name, what)
		return
	}
	if path == "/v1/registry/probes" {
		if !get {
			notAllowed(w, "GET", false)
			return
		}
		writeJSON(w, 200, s.probeAggregate())
		return
	}
	if path == "/v1/admin/probes" {
		if !get {
			notAllowed(w, "GET", false)
			return
		}
		s.adminProbes(w)
		return
	}
	if strings.HasPrefix(path, "/v1/admin/") {
		s.adminAPI(w, r)
		return
	}
	if path == "/v1/publishers" {
		if !get {
			notAllowed(w, "GET", false)
			return
		}
		if p.Kind == "client" {
			apierr.Write(w, apierr.Forbidden, "publisher keys are for node keys (and the admin key)")
			return
		}
		writeJSON(w, 200, map[string]any{"publishers": s.publishersJSON()})
		return
	}
	if path == "/v1/trust" {
		if !get {
			notAllowed(w, "GET", false)
			return
		}
		if p.Kind == "client" {
			apierr.Write(w, apierr.Forbidden, "trust updates are for node keys (and the admin key)")
			return
		}
		ups, err := s.trustUpdatesJSON()
		if err != nil {
			apierr.Write(w, apierr.Internal, "reading the trust updates failed")
			return
		}
		writeJSON(w, 200, map[string]any{"updates": ups})
		return
	}
	if path == "/v1/revocations" {
		if !get {
			notAllowed(w, "GET", false)
			return
		}
		if p.Kind == "client" {
			apierr.Write(w, apierr.Forbidden, "revocation lists are for node keys (and the admin key)")
			return
		}
		s.nodeRevocations(w) // revocations.go
		return
	}
	if path == "/v1/recipes/match" {
		if !get {
			notAllowed(w, "GET", false)
			return
		}
		s.nodeRecipesMatch(w, r, p.Name)
		return
	}
	if path == "/v1/packages" || strings.HasPrefix(path, "/v1/packages/") {
		s.packagesAPI(w, r, p.Kind)
		return
	}
	m := modelPath.FindStringSubmatch(path)
	if m == nil {
		apierr.Write(w, apierr.NotFound, "unknown endpoint "+trunc(path, 80))
		return
	}
	id, isRun := m[1], m[2] != ""
	if !p.Allows(id) || !s.nodes.Has(id) || !s.visibleTo(p, id) {
		// Out-of-scope models look the same as missing ones, so keys cannot probe what exists.
		apierr.Write(w, apierr.ModelNotFound, s.noModelFor(p, id))
		return
	}
	ri.model = id
	if isRun {
		if !post {
			notAllowed(w, "POST", false)
			return
		}
		s.runModel(w, r, p, id, false)
		return
	}
	if !get {
		notAllowed(w, "GET", false)
		return
	}
	mo, names, ok := s.visibleModel(p, id)
	if !ok {
		apierr.Write(w, apierr.ModelNotFound, s.noModelFor(p, id))
		return
	}
	writeJSON(w, 200, s.modelJSON(mo, names))
}

func parseHop(v string) (int, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, true
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 || n > 64 {
		return 0, false
	}
	return n, true
}

func trunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// modelJSON is one model as in the phone hub's GET /v1/models, with location "peer:<best node>" and the list of
// nodes offering it (best first).
func (s *Server) modelJSON(mo protocol.Model, nodeNames []string) *jsonobj.Object {
	o := jsonobj.New()
	o.Set("id", mo.ID)
	o.Set("version", mo.Version)
	name := mo.Name
	if name == "" {
		name = mo.ID
	}
	o.Set("name", name)
	o.Set("task", mo.Task)
	o.Set("state", mo.State)
	if mo.Backend == "" {
		o.Set("backend", nil)
	} else {
		o.Set("backend", mo.Backend)
	}
	if len(mo.Input) > 0 {
		o.SetRaw("input", mo.Input)
	}
	if len(mo.Output) > 0 {
		o.SetRaw("output", mo.Output)
	}
	if mo.MemoryMB > 0 {
		o.Set("memoryMB", mo.MemoryMB)
	}
	loc := ""
	if len(nodeNames) > 0 {
		loc = "peer:" + nodeNames[0]
	}
	o.Set("location", loc)
	o.Set("nodes", nodeNames)
	return o
}

func (s *Server) listModels(w http.ResponseWriter, p *auth.Principal) {
	out := []*jsonobj.Object{}
	for _, e := range s.nodes.Catalog() {
		if !p.Allows(e.Model.ID) {
			continue
		}
		if mo, names, ok := s.visibleModel(p, e.Model.ID); ok {
			out = append(out, s.modelJSON(mo, names))
		}
	}
	o := jsonobj.New()
	o.Set("models", out)
	o.Set("rejected", []any{})
	if why := s.whyNoModels(p); why != "" {
		o.Set("hint", why)
	}
	o.Set("servedBy", s.cfg.Name)
	writeJSON(w, 200, o)
}

func (s *Server) health(w http.ResponseWriter) {
	cat := s.nodes.Catalog()
	loaded, queue := 0, 0
	for _, e := range cat {
		if e.Model.State == "loaded" {
			loaded++
		}
	}
	var served int64
	for _, n := range s.nodes.Snapshot() {
		queue += n.Queue
		served += n.Served
	}
	def := ""
	var backend any
	for _, e := range cat {
		if e.Model.ID == s.defaultEmbeddingModel(&auth.Principal{Kind: auth.KindAdmin}) {
			def, backend = e.Model.ID, e.Model.Backend
		}
	}
	o := jsonobj.New()
	o.Set("ok", true)
	o.Set("name", s.cfg.Name)
	o.Set("version", s.build.Version)
	o.Set("models", map[string]int{"installed": len(cat), "loaded": loaded, "rejected": 0})
	o.Set("queue", queue)
	o.Set("served", served)
	if def == "" {
		o.Set("model", nil)
	} else {
		o.Set("model", def)
	}
	o.Set("backend", backend)
	o.Set("nodes", len(s.nodes.Snapshot()))
	writeJSON(w, 200, o)
}

// defaultEmbeddingModel is the configured model if available, else the first image-embedding model (by id).
func (s *Server) defaultEmbeddingModel(p *auth.Principal) string {
	if id := s.cfg.DefaultEmbeddingModel; id != "" {
		if s.nodes.Has(id) && p.Allows(id) && s.visibleTo(p, id) {
			return id
		}
		return ""
	}
	for _, e := range s.nodes.Catalog() {
		if e.Model.Task == "image-embedding" && p.Allows(e.Model.ID) && s.visibleTo(p, e.Model.ID) {
			return e.Model.ID
		}
	}
	return ""
}

// readBody reads at most limit bytes. It writes the error itself and returns ok=false on failure.
func readBody(w http.ResponseWriter, r *http.Request, limit int64, fail func(http.ResponseWriter, apierr.Code, string)) ([]byte, bool) {
	if r.ContentLength > limit {
		fail(w, apierr.PayloadTooLarge, fmt.Sprintf("body larger than %d MB", limit>>20))
		return nil, false
	}
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			fail(w, apierr.PayloadTooLarge, fmt.Sprintf("body larger than %d MB", limit>>20))
		} else if r.ContentLength > 0 && int64(len(b)) < r.ContentLength {
			fail(w, apierr.BadRequest, "body shorter than Content-Length")
		} else {
			fail(w, apierr.BadRequest, "could not read the body")
		}
		return nil, false
	}
	info(r).bytesIn = int64(len(b))
	return b, true
}

// imageType sniffs an image body: JPEG, PNG, WebP, GIF, BMP, HEIF/HEIC and AVIF.
func imageType(b []byte) (string, bool) {
	if ct := http.DetectContentType(b); strings.HasPrefix(ct, "image/") {
		return ct, true
	}
	if len(b) >= 12 && string(b[4:8]) == "ftyp" {
		switch string(b[8:12]) {
		case "heic", "heix", "hevc", "heim", "heis", "mif1", "msf1":
			return "image/heif", true
		case "avif", "avis":
			return "image/avif", true
		}
	}
	return "", false
}

func (s *Server) maxBody() int64 { return int64(s.cfg.MaxBodyMB) << 20 }

// runModel is POST /v1/models/{id}/run and /v1/embed: read and check the body, route it, pass the answer through.
func (s *Server) runModel(w http.ResponseWriter, r *http.Request, p *auth.Principal, id string, legacy bool) {
	ri := info(r)
	ri.model = id
	mo, _, ok := s.nodes.Model(id)
	if !ok || !p.Allows(id) {
		apierr.Write(w, apierr.ModelNotFound, s.noModelFor(p, id))
		return
	}
	if sealing.IsContentType(r.Header.Get("Content-Type")) {
		s.runSealed(w, r, p, id, legacy) // sealed.go: forwarded unopened to the node holding the job key
		return
	}
	if s.cfg.Hosted { // hosted.go
		refuseUnsealed(w, apierr.Write, "unsealed relay is off")
		return
	}
	body, ok := readBody(w, r, s.maxBody(), apierr.Write)
	if !ok {
		return
	}
	if len(body) == 0 {
		apierr.Write(w, apierr.LengthRequired, "a body with the image is required")
		return
	}
	var ct string
	if mo.Task == "text-embedding" {
		ct = "text/plain; charset=utf-8"
	} else if ct, ok = imageType(body); !ok {
		apierr.Write(w, apierr.UnsupportedMediaType, "body is not a JPEG, PNG, WebP, GIF, BMP, HEIF or AVIF image")
		return
	}
	answerAfter(w, s.requestTime())
	out, f := s.route(r.Context(), ri, id, ct, body)
	if legacy {
		var output struct {
			Embedding json.RawMessage `json:"embedding"`
		}
		if f == nil && out.status == 200 && out.obj.Get("output", &output) && len(output.Embedding) > 0 {
			var v []json.RawMessage
			if json.Unmarshal(output.Embedding, &v) == nil {
				out.obj.Set("dim", len(v))
				out.obj.SetRaw("embedding", output.Embedding)
			}
		}
	}
	answer(w, ri, out, f)
}

// requestTime is timeouts.requestSec.
func (s *Server) requestTime() time.Duration {
	return time.Duration(s.cfg.Timeouts.RequestSec) * time.Second
}

// answerAfter moves w's write deadline behind a run of at most d that starts now, and returns it. The listener's
// writeSec counts from the request's header, so without this a slow upload or a long run loses its answer. Call it
// before the run: HTTP/2 resets the stream as soon as the deadline passes.
func answerAfter(w http.ResponseWriter, d time.Duration) time.Time {
	until := time.Now().Add(d + nodes.WriteMax + 10*time.Second)
	_ = http.NewResponseController(w).SetWriteDeadline(until)
	return until
}

// answer sends a run's outcome on the native API: the node's own answer unchanged, or the failure.
func answer(w http.ResponseWriter, ri *reqInfo, out routed, f *apierr.Failure) {
	if f != nil {
		fail(w, ri, f, apierr.Write)
		return
	}
	writePathHeaders(w, ri)
	if out.retryAfter > 0 {
		apierr.RetryAfter(w, out.retryAfter)
	}
	writeJSON(w, out.status, out.obj)
}

// fail sends f in the shape of the API that write belongs to, with the path and Retry-After headers.
func fail(w http.ResponseWriter, ri *reqInfo, f *apierr.Failure, write func(http.ResponseWriter, apierr.Code, string)) {
	writePathHeaders(w, ri)
	if f.RetryAfter > 0 {
		apierr.RetryAfter(w, f.RetryAfter)
	}
	write(w, f.Code, f.Message)
}

type routed struct {
	status     int
	obj        *jsonobj.Object
	retryAfter int
	took       time.Duration // the node's time
}

// failure is the node's own error answer as a Failure, for the APIs that translate it; nil for a 200.
func (out routed) failure() *apierr.Failure {
	if out.status == 200 {
		return nil
	}
	var e struct{ Code, Message string }
	out.obj.Get("error", &e)
	return &apierr.Failure{Code: apierr.Code{Status: out.status, Name: e.Code}, Message: e.Message, RetryAfter: out.retryAfter}
}

// route sends one body to a node and turns its answer into what the client gets, like the phone hub's peerAnswer:
// 200 → the node's JSON with servedBy=<node> and via=<hub>; the node's own errors pass through unchanged, except
// 401/403 (the hub's credentials for the node, not the client's) and non-JSON answers, which become 502.
// route runs one request among the listings the caller may use, holding credits around it.
func (s *Server) route(ctx context.Context, ri *reqInfo, id, ct string, body []byte) (routed, *apierr.Failure) {
	ri.inference = true
	return s.routeMarket(nodes.WithClientLAN(ctx, ri.lan), ri, id, ct, body)
}

// runOn sends the request to the best node sel allows and turns its answer into a routed answer.
func (s *Server) runOn(ctx context.Context, ri *reqInfo, id, ct string, body []byte, sel nodes.Selector) (routed, nodes.Routed, *apierr.Failure) {
	timeout := s.requestTime()
	if ri.timeout > 0 { // chat (openai.chatTimeoutSec)
		timeout = ri.timeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if ri.sealedTo != "" {
		sel = onlySealedNode(sel, ri.sealedTo) // sealed.go
	} else if s.cfg.Hosted { // hosted.go: every relayed body passes here, so no route can relay plaintext
		return routed{}, nodes.Routed{}, apierr.Fail(apierr.SealingRequired, "unsealed relay is off: %s", sealingPointer)
	}
	ctx = nodes.WithOtherOwner(ctx, s.otherOwnerFn(ri)) // the run frame's "otherOwner" (revocations.go)
	res, err := s.nodes.RunSelect(ctx, id, ct, body, sel)
	if err != nil {
		var re *nodes.RunError
		if errors.As(err, &re) {
			ri.node = re.Node
			return routed{}, res, &apierr.Failure{Code: re.Code, Message: ri.redactNodes(re.Message), RetryAfter: re.RetryAfter}
		}
		return routed{}, res, apierr.Fail(apierr.Internal, "routing failed")
	}
	ri.node, ri.path = res.Node, res.Path
	bad := func(msg string) (routed, nodes.Routed, *apierr.Failure) {
		return routed{}, res, apierr.Fail(apierr.PeerUnavailable, "%s", ri.redactNodes(msg))
	}
	if res.Body == nil {
		return bad(fmt.Sprintf("node %s answered %d without JSON", res.Node, res.Status))
	}
	o, perr := jsonobj.Parse(res.Body)
	if perr != nil {
		return bad(fmt.Sprintf("node %s answered %d without a JSON object", res.Node, res.Status))
	}
	if res.Status == 200 {
		o.Set("servedBy", ri.shownNode(res.Node)) // another account's device: its alias (alias.go)
		o.Set("via", s.cfg.Name)
		o.Set("path", res.Path)
		return routed{status: 200, obj: o, took: res.Duration}, res, nil
	}
	var e struct {
		Code string `json:"code"`
	}
	hasErr := o.Get("error", &e)
	if res.Status == 401 || res.Status == 403 {
		return bad(fmt.Sprintf("node %s rejected this hub (%d %s); check its token", res.Node, res.Status, e.Code))
	}
	if e.Code == "model_not_found" {
		s.nodes.ForgetModel(res.Node, id)
	}
	if !hasErr {
		return bad(fmt.Sprintf("node %s answered %d", res.Node, res.Status))
	}
	ra := res.RetryAfter
	if ra == 0 && (res.Status == 429 || res.Status == 503) {
		ra = 1
	}
	return routed{status: res.Status, obj: o, retryAfter: ra, took: res.Duration}, res, nil
}

func secondsAgo(now, t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return int(now.Sub(t).Seconds())
}

// ScopeNodesRead lets a client key see full node details on GET /v1/nodes (as the admin key does).
const ScopeNodesRead = "nodes:read"

func canReadNodes(p *auth.Principal) bool {
	if p.Kind == auth.KindAdmin {
		return true
	}
	for _, s := range p.Scopes {
		if s == ScopeNodesRead {
			return true
		}
	}
	return false
}

// listNodes is GET /v1/nodes (key "nodes") and its legacy alias /v1/peers (key "peers"). The admin key (or a key
// with the "nodes:read" scope) gets the phone hub's full shape plus WebSocket extras (device, queue, inFlight,
// latencyMs, connectedSecondsAgo). Other keys only see {name, reachable, online, models} for nodes offering a
// model in their scope, so addresses, pins and device details stay private.
func (s *Server) listNodes(w http.ResponseWriter, path string, p *auth.Principal) {
	key := "nodes"
	if strings.HasPrefix(path, "/v1/peers") {
		key = "peers"
	}
	full := canReadNodes(p)
	now := s.nodes.Now()
	list := []*jsonobj.Object{}
	var listings map[string]store.Listing
	if p.Kind != auth.KindAdmin {
		listings = s.listingIndex()
	}
	shares := sync.OnceValue(func() store.Shares { return s.sharesWith(p.Owner) })
	for _, n := range s.nodes.Snapshot() {
		// Non-admin keys see only their owner's nodes and nodes with an enabled market listing, and on those
		// only the models they may use (also with nodes:read).
		owner := s.ownerOfKey(n.KeyID)
		var allowed []string
		var models []protocol.Model
		for _, m := range n.Models {
			if p.Allows(m.ID) && s.nodeModelVisible(p, n.Name, owner, m, listings) {
				allowed = append(allowed, m.ID)
				models = append(models, m)
			}
		}
		if p.Kind != auth.KindAdmin {
			if len(allowed) == 0 {
				continue
			}
			n.Models = models
			lat := map[string]float64{}
			for _, id := range allowed {
				if v, ok := n.LatencyMS[id]; ok {
					lat[id] = v
				}
			}
			n.LatencyMS = lat
		}
		o := jsonobj.New()
		// Another account's device (a market listing): the short shape under its alias, also with nodes:read, so
		// no seller's account, device name, label or address reaches a buyer (alias.go).
		other := p.Kind != auth.KindAdmin && owner != p.Owner && !shares().Device(n.KeyID) // alias.go: a device shared with p's account keeps its name
		if other && s.perBuyerKeys() && s.cfg.Market.RequirePerBuyerKeys && !n.PerBuyer {  // not offered to p (alias.go): not listed either
			continue
		}
		if !full || other {
			if len(allowed) == 0 {
				continue
			}
			name := n.Name
			if other {
				name = s.aliasFor(p.Owner, n.Name, n.KeyID, n.PerBuyer) // alias.go: per buyer with market.perBuyerKeys
			}
			o.Set("name", name)
			o.Set("reachable", n.Online)
			o.Set("online", n.Online)
			o.Set("models", allowed)
			list = append(list, o)
			continue
		}
		o.Set("name", n.Name)
		if n.URL == "" {
			o.Set("url", nil)
			o.Set("certSha256", nil)
		} else {
			o.Set("url", n.URL)
			o.Set("certSha256", n.CertSha256)
		}
		o.Set("source", n.Source)
		o.Set("reachable", n.Online)
		ids := make([]string, len(n.Models))
		for i, m := range n.Models {
			ids[i] = m.ID
		}
		o.Set("models", ids)
		details := make([]*jsonobj.Object, len(n.Models))
		for i, m := range n.Models {
			details[i] = s.modelJSON(m, nil)
			details[i].Set("location", "local")
			details[i].Delete("nodes")
		}
		o.Set("modelDetails", details)
		o.Set("lastPollSecondsAgo", secondsAgo(now, n.LastSeen))
		o.Set("lastSeenSecondsAgo", secondsAgo(now, n.LastSeen))
		if n.LastError == "" {
			o.Set("error", nil)
		} else {
			o.Set("error", n.LastError)
		}
		o.Set("label", n.Label)
		o.Set("version", n.AppVersion)
		if n.Capacity != nil {
			o.Set("capacity", n.Capacity)
		}
		o.Set("device", n.Device)
		o.Set("queue", n.Queue)
		o.Set("inFlight", n.InFlight)
		o.Set("latencyMs", n.LatencyMS)
		o.Set("served", n.Served)
		o.Set("failures", n.Failures)
		o.Set("connectedSecondsAgo", secondsAgo(now, n.ConnectedAt))
		o.Set("protections", n.Protections)              // null: the node reports none (not offered on the market)
		o.Set("lanLink", n.LANLink)                      // the hub link is on the LAN: relayed jobs from LAN clients are local
		o.Set("sealing", sealingJSON(n.JobKey))          // job key + device fingerprint to pin (sealed.go); null = none
		if p.Kind == auth.KindAdmin && n.Direct != nil { // LAN endpoints: admin only, never nodes:read
			o.Set("direct", n.Direct)
		}
		list = append(list, o)
	}
	o := jsonobj.New()
	o.Set(key, list)
	o.Set("discovered", []any{})
	o.Set("servedBy", s.cfg.Name)
	writeJSON(w, 200, o)
}

func (s *Server) registerNode(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	ri := info(r)
	if !s.cfg.Nodes.AllowHTTPSNodes {
		apierr.Write(w, apierr.Unavailable, "HTTPS node registration is disabled on this hub; connect over WebSocket (GET /v1/nodes/connect)")
		return
	}
	if r.ContentLength <= 0 && r.Header.Get("Transfer-Encoding") == "" {
		apierr.Write(w, apierr.LengthRequired, "Content-Length is required")
		return
	}
	body, ok := readBody(w, r, nodes.MaxRegisterBytes, func(w http.ResponseWriter, c apierr.Code, m string) {
		if c == apierr.PayloadTooLarge {
			m = "registration larger than 64 KB"
		}
		apierr.Write(w, c, m)
	})
	if !ok {
		return
	}
	var reg nodes.Registration
	if json.Unmarshal(body, &reg) != nil {
		apierr.Write(w, apierr.BadRequest, "registration must be a JSON object")
		return
	}
	ri.node = p.Name
	reg.KeyState = s.keyActive
	ans, rerr := s.nodes.Register(p.Name, p.KeyID, ri.ip, reg)
	if rerr != nil {
		apierr.Write(w, rerr.Code, rerr.Message)
		return
	}
	writeJSON(w, 200, ans)
}

// registryList is GET /v1/registry. The admin key sees every result; other keys see the operator's results and
// their own owner's (other owners' submissions reach them only as the k-anonymous public aggregates).
func (s *Server) registryList(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	latest := q.Get("latest") == "1" || q.Get("latest") == "true"
	f := store.Filter{Model: q.Get("model"), Device: q.Get("device"), Status: q.Get("status"), Backend: q.Get("backend"),
		Latest: latest, Limit: min(limit, 5000)}
	if p.Kind != auth.KindAdmin {
		f.Owners = []int64{store.HomeOwner, p.Owner}
	}
	res, err := s.st.Results(f)
	if err != nil {
		apierr.Write(w, apierr.BadRequest, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"results": res, "count": len(res)})
}

// registrySubmit is POST /v1/registry/results: one result object or {"results":[…]}. Node keys may omit the
// device (their connected device is used) and are filed as source "auto"; the admin key files "manual" results.
func (s *Server) registrySubmit(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	body, ok := readBody(w, r, 1<<20, apierr.Write)
	if !ok {
		return
	}
	var batch struct {
		Results []store.Result `json:"results"`
	}
	if err := json.Unmarshal(body, &batch); err != nil || batch.Results == nil {
		var one store.Result
		if err := json.Unmarshal(body, &one); err != nil {
			apierr.Write(w, apierr.BadRequest, "body must be a result object or {\"results\":[…]}")
			return
		}
		batch.Results = []store.Result{one}
	}
	if len(batch.Results) > 256 {
		apierr.Write(w, apierr.BadRequest, "at most 256 results per request")
		return
	}
	var dev *protocol.Device
	if p.Kind == "node" {
		for _, n := range s.nodes.Snapshot() {
			if n.Name == p.Name {
				d := n.Device
				dev = &d
			}
		}
	}
	ids := []int64{}
	for i, res := range batch.Results {
		res.SubmittedBy, res.Owner, res.Via, res.Hidden, res.KeyID = p.Name, p.Owner, store.ViaAPI, false, 0
		if p.Kind == "node" {
			res.Source, res.KeyID = "auto", p.KeyID
			if res.Device.Manufacturer == "" && dev != nil {
				res.Device = store.Device{Manufacturer: dev.Manufacturer, Model: dev.Model, SoC: dev.SoC, OS: dev.OS, RAMMB: dev.RAMMB, Accelerators: dev.Accelerators}
			}
			if pd, ok := s.probedDevice(p.Name, res.Device); ok { // a probed node cannot claim another device
				res.Device = pd
			}
		} else if res.Source == "" {
			res.Source = "manual"
		}
		res.Date = time.Time{}
		id, err := s.st.AddResult(res)
		if err != nil {
			apierr.Write(w, apierr.BadRequest, fmt.Sprintf("results[%d]: %v", i, err))
			return
		}
		ids = append(ids, id)
	}
	writeJSON(w, 201, map[string]any{"ok": true, "ids": ids})
}
