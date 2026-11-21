// SPDX-License-Identifier: Apache-2.0

package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/jsonobj"
	"kinherd.dev/hub/server/internal/nodes"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

// Budgets, teams and token limits (docs/SERVER.md, "Budgets, teams and alerts"). The hard guarantee is in the
// store: Reserve refuses a hold that would take the key's or its team's spend in the current window over the cap,
// inside the ledger transaction. The checks here only pick offers that fit and explain refusals early.

// budgetLeft is the most p may still reserve: min over the key's and its team's caps. limited is false when
// neither has one; binding is the cap that leaves the least.
func (s *Server) budgetLeft(p *auth.Principal) (left credits.Micro, limited bool, binding store.BudgetState, err error) {
	if p == nil || p.Kind == auth.KindAdmin || p.KeyID == 0 {
		return 0, false, binding, nil
	}
	ks, ts, err := s.st.KeyBudget(p.KeyID, p.Name, time.Now())
	if err != nil {
		return 0, false, binding, err
	}
	for _, st := range []*store.BudgetState{&ks, ts} {
		if st == nil || st.Remaining == nil {
			continue
		}
		if !limited || *st.Remaining < left {
			left, limited, binding = *st.Remaining, true, *st
		}
	}
	return left, limited, binding, nil
}

// budgetMessage explains a refusal by cap st for a call that needs at least need credits.
func budgetMessage(st store.BudgetState, need credits.Micro) (string, int) {
	what := st.Scope + " " + st.Name
	if st.Period != store.PeriodNone {
		what += " " + st.Period
	}
	msg := fmt.Sprintf("%s budget of %s credits would be exceeded: %s spent or reserved, this call needs %s", what, *st.MaxBudget, st.Spent, need)
	retry := 0
	if st.ResetAt != nil {
		msg += "; resets at " + st.ResetAt.UTC().Format(time.RFC3339)
		retry = int(time.Until(*st.ResetAt).Seconds()) + 1
	}
	return msg, retry
}

// withinBudget drops priced offers that the key's and team's remaining budgets cannot cover, and fails with
// budget_exceeded (and the seconds until the binding window resets) when none is left. Free offers always stay.
func (s *Server) withinBudget(b buyer, os []offer) ([]offer, credits.Micro, bool, *apierr.Code, string, int) {
	priced := false
	for _, o := range os {
		if o.quote > 0 {
			priced = true
		}
	}
	if !priced {
		return os, 0, false, nil, "", 0
	}
	left, limited, binding, err := s.budgetLeft(b.p)
	if err != nil {
		c := apierr.Unavailable
		return nil, 0, false, &c, "could not read the budget; try again", 0
	}
	if !limited {
		return os, 0, false, nil, "", 0
	}
	var out []offer
	for _, o := range os {
		if o.quote <= left {
			out = append(out, o)
		}
	}
	if len(out) == 0 {
		s.metrics.BudgetDenied(binding.Scope)
		if binding.MaxBudget != nil {
			s.budgetReached(b.p.Owner, binding.Scope, binding.ID, *binding.MaxBudget, binding.ResetAt)
		}
		if s.alerts != nil {
			s.alerts.enqueue(b.p.KeyID)
		}
		msg, retry := budgetMessage(binding, cheapest(os))
		c := apierr.BudgetExceeded
		return nil, left, true, &c, msg, retry
	}
	return out, left, true, nil, "", 0
}

// budgetRetry is the Retry-After of a budget refusal from the store (0 for other codes).
func (s *Server) budgetRetry(p *auth.Principal, code *apierr.Code) int {
	if code == nil || code.Name != apierr.BudgetExceeded.Name {
		return 0
	}
	s.metrics.BudgetDenied("reserve")
	_, _, binding, err := s.budgetLeft(p)
	if err != nil || binding.ResetAt == nil {
		return 0
	}
	return int(time.Until(*binding.ResetAt).Seconds()) + 1
}

// --- token usage ---

// usageOf is the token count of a node's answer: the WebSocket result's "usage", else a top-level
// "usage":{"input_tokens","output_tokens"} in the answer body (HTTPS nodes). nil when there is none.
func usageOf(res nodes.Routed, obj *jsonobj.Object) *protocol.Usage {
	if res.Usage.Valid() {
		return res.Usage
	}
	if obj == nil {
		return nil
	}
	var u struct {
		In  *int64 `json:"input_tokens"`
		Out *int64 `json:"output_tokens"`
		// OpenAI's names, in a chat model's chat.completion answer
		Prompt     *int64 `json:"prompt_tokens"`
		Completion *int64 `json:"completion_tokens"`
	}
	if !obj.Get("usage", &u) {
		return nil
	}
	if u.In == nil && u.Out == nil {
		u.In, u.Out = u.Prompt, u.Completion
	}
	if u.In == nil && u.Out == nil {
		return nil
	}
	pu := &protocol.Usage{}
	if u.In != nil {
		pu.InputTokens = *u.In
	}
	if u.Out != nil {
		pu.OutputTokens = *u.Out
	}
	if !pu.Valid() {
		return nil
	}
	return pu
}

// tokensToCount is how many of one report's tokens count against p's token limits. Usage is the node's word and
// is not covered by the buyer's signed receipt, and the node may belong to another owner (a seller): one report
// counts at most tokens.maxPerRequest, and one from another owner's node at most a quarter of the smallest token
// limit that applies to p, so a dishonest seller can never fill a buyer's or its team's window with one report
// (each report is one request the buyer made: a relayed run, or a direct use with a valid receipt). Usage never
// affects what anyone is charged.
func (s *Server) tokensToCount(p *auth.Principal, nodeOwner int64, u *protocol.Usage) int64 {
	if p == nil || !u.Valid() {
		return 0
	}
	n := min(u.Total(), int64(max(s.cfg.Tokens.MaxPerRequest, 1)))
	if nodeOwner == p.Owner {
		return n
	}
	limit := int64(0)
	for _, l := range []int{p.TPMLimit, teamTPM(p)} {
		if l > 0 && (limit == 0 || int64(l) < limit) {
			limit = int64(l)
		}
	}
	if limit > 0 {
		n = min(n, max(limit/4, 1))
	}
	return n
}

func teamTPM(p *auth.Principal) int {
	if p.Team == nil {
		return 0
	}
	return p.Team.TPMLimit
}

// countUsage records a relayed run's tokens (bounded by tokensToCount) against the caller's token limits and puts
// the node's report in the answer. nodeOwner is the owner of the node that served it (-1 when unknown: treated as
// another owner's).
func (s *Server) countUsage(p *auth.Principal, nodeOwner int64, ri *reqInfo, res nodes.Routed, out *routed) {
	if out == nil || out.obj == nil {
		return
	}
	u := usageOf(res, out.obj)
	if u == nil && ri != nil && ri.estimate != nil && out.status == 200 { // a chat node that reports no usage
		u = ri.estimate(out.obj)
	}
	if ri != nil && ri.tokenFloor > 0 && out.status == 200 { // sealed text runs: never below the floor (sealed.go)
		u = withTokenFloor(u, ri.tokenFloor)
	}
	if u == nil {
		return
	}
	s.auth.RecordTokens(p, s.tokensToCount(p, nodeOwner, u))
	s.metrics.Tokens(res.Node, u)
	out.obj.Set("usage", map[string]int64{"input_tokens": u.InputTokens, "output_tokens": u.OutputTokens, "total_tokens": u.Total()})
}

// countPartialUsage counts a run that failed after the node started on it (cancelled by the caller, timed out,
// lost mid-stream): the larger of what the node reported (it may send its count after a cancel) and the caller's
// estimate, part by part. Runs without an estimate (vision models) count only what the node reported.
func (s *Server) countPartialUsage(p *auth.Principal, nodeOwner int64, ri *reqInfo, res nodes.Routed) {
	var u *protocol.Usage
	if res.Usage.Valid() {
		c := *res.Usage
		u = &c
	}
	if ri != nil && ri.estimate != nil {
		if e := ri.estimate(nil); e.Valid() {
			if u == nil {
				u = e
			} else {
				u.InputTokens, u.OutputTokens = max(u.InputTokens, e.InputTokens), max(u.OutputTokens, e.OutputTokens)
			}
		}
	}
	if u == nil {
		return
	}
	s.auth.RecordTokens(p, s.tokensToCount(p, nodeOwner, u))
	s.metrics.Tokens(res.Node, u)
}

// --- API ---

// budgetPath reports whether an admin path is one of the budget endpoints.
func budgetPath(path string) bool {
	if rest, ok := strings.CutPrefix(path, "/owners/"); ok {
		_, action, _ := strings.Cut(rest, "/")
		return action == "teams" || strings.HasPrefix(action, "teams/") || action == "budget" || action == "alerts"
	}
	if rest, ok := strings.CutPrefix(path, "/keys/"); ok {
		_, action, _ := strings.Cut(rest, "/")
		return action == "limits"
	}
	return false
}

func decodeStrict(body []byte, v any) error {
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

// adminBudget serves:
//
//	GET, POST          /v1/admin/owners/{id}/teams
//	GET, PATCH, DELETE /v1/admin/owners/{id}/teams/{team}
//	PUT, DELETE        /v1/admin/owners/{id}/teams/{team}/keys/{key}   assign / remove a key of the same owner
//	GET                /v1/admin/owners/{id}/budget?period=           spend per key and team in the current window
//	GET, PUT           /v1/admin/owners/{id}/alerts                    budget alert thresholds and webhook
//	GET, PUT           /v1/admin/keys/{id}/limits                      team, maxBudget, budgetPeriod, tpmLimit
//
// Every team and key is looked up under the owner in the path, so an id of another owner's team or key answers
// 404 exactly like a missing one.
func (s *Server) adminBudget(w http.ResponseWriter, r *http.Request, path string) {
	if rest, ok := strings.CutPrefix(path, "/keys/"); ok {
		idStr, _, _ := strings.Cut(rest, "/")
		id, err := strconv.ParseInt(idStr, 10, 64)
		if err != nil || id <= 0 {
			apierr.Write(w, apierr.NotFound, "unknown endpoint "+trunc(r.URL.Path, 80))
			return
		}
		s.keyLimitsAPI(w, r, id)
		return
	}
	rest := strings.TrimPrefix(path, "/owners/")
	parts := strings.Split(rest, "/")
	owner, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		apierr.Write(w, apierr.NotFound, "unknown endpoint "+trunc(r.URL.Path, 80))
		return
	}
	if _, err := s.st.Owner(owner); err != nil {
		apierr.Write(w, apierr.NotFound, "no owner with id "+parts[0])
		return
	}
	switch {
	case len(parts) == 2 && parts[1] == "budget":
		if r.Method != http.MethodGet {
			notAllowed(w, "GET", false)
			return
		}
		s.budgetReport(w, r, owner)
	case len(parts) == 2 && parts[1] == "alerts":
		s.alertsAPI(w, r, owner)
	case len(parts) == 2 && parts[1] == "teams":
		switch r.Method {
		case http.MethodGet:
			s.writeTeams(w, owner)
		case http.MethodPost:
			body, ok := readBody(w, r, 16<<10, apierr.Write)
			if !ok {
				return
			}
			var in store.TeamInput
			if err := decodeStrict(body, &in); err != nil {
				apierr.Write(w, apierr.BadRequest, "body: "+err.Error())
				return
			}
			t, err := s.st.CreateTeam(owner, in)
			if errors.Is(err, store.ErrTeamExists) {
				apierr.Write(w, apierr.Conflict, err.Error())
				return
			}
			if err != nil {
				apierr.Write(w, apierr.BadRequest, err.Error())
				return
			}
			writeJSON(w, 201, map[string]any{"team": t})
		default:
			notAllowed(w, "GET, POST", false)
		}
	case len(parts) >= 3 && parts[1] == "teams":
		tid, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil {
			apierr.Write(w, apierr.NotFound, "unknown endpoint "+trunc(r.URL.Path, 80))
			return
		}
		t, err := s.st.Team(owner, tid)
		if err != nil {
			apierr.Write(w, apierr.NotFound, fmt.Sprintf("owner %d has no team %d", owner, tid))
			return
		}
		if len(parts) == 5 && parts[3] == "keys" {
			s.teamKeyAPI(w, r, owner, t, parts[4])
			return
		}
		if len(parts) != 3 {
			apierr.Write(w, apierr.NotFound, "unknown endpoint "+trunc(r.URL.Path, 80))
			return
		}
		switch r.Method {
		case http.MethodGet:
			st, _ := s.st.TeamBudget(t, time.Now())
			writeJSON(w, 200, map[string]any{"team": t, "budget": st})
		case http.MethodPatch:
			body, ok := readBody(w, r, 16<<10, apierr.Write)
			if !ok {
				return
			}
			var in store.TeamInput
			if err := decodeStrict(body, &in); err != nil {
				apierr.Write(w, apierr.BadRequest, "body: "+err.Error())
				return
			}
			t, err := s.st.UpdateTeam(owner, tid, in)
			if errors.Is(err, store.ErrTeamExists) {
				apierr.Write(w, apierr.Conflict, err.Error())
				return
			}
			if err != nil {
				apierr.Write(w, apierr.BadRequest, err.Error())
				return
			}
			s.auth.Invalidate()
			writeJSON(w, 200, map[string]any{"team": t})
		case http.MethodDelete:
			if err := s.st.DeleteTeam(owner, tid); err != nil {
				apierr.Write(w, apierr.NotFound, fmt.Sprintf("owner %d has no team %d", owner, tid))
				return
			}
			s.auth.Invalidate()
			writeJSON(w, 200, map[string]any{"ok": true})
		default:
			notAllowed(w, "GET, PATCH, DELETE", false)
		}
	default:
		apierr.Write(w, apierr.NotFound, "unknown endpoint "+trunc(r.URL.Path, 80))
	}
}

func (s *Server) writeTeams(w http.ResponseWriter, owner int64) {
	ts, err := s.st.Teams(owner)
	if err != nil {
		apierr.Write(w, apierr.Internal, "teams query failed")
		return
	}
	writeJSON(w, 200, map[string]any{"owner": owner, "teams": ts})
}

// teamKeyAPI assigns (PUT) or removes (DELETE) key keyStr of owner to/from team t.
func (s *Server) teamKeyAPI(w http.ResponseWriter, r *http.Request, owner int64, t store.Team, keyStr string) {
	kid, err := strconv.ParseInt(keyStr, 10, 64)
	if err != nil {
		apierr.Write(w, apierr.NotFound, "unknown endpoint "+trunc(r.URL.Path, 80))
		return
	}
	k, err := s.st.KeyByID(kid)
	if err != nil || k.Owner != owner || k.RevokedAt != nil {
		apierr.Write(w, apierr.NotFound, fmt.Sprintf("owner %d has no active key %d", owner, kid))
		return
	}
	var team int64
	switch r.Method {
	case http.MethodPut:
		team = t.ID
	case http.MethodDelete:
		cur, err := s.st.KeyLimitsOf(kid)
		if err != nil {
			apierr.Write(w, apierr.Internal, "limits query failed")
			return
		}
		if cur.Team != t.ID {
			apierr.Write(w, apierr.NotFound, fmt.Sprintf("key %d is not in team %d", kid, t.ID))
			return
		}
	default:
		notAllowed(w, "PUT, DELETE", false)
		return
	}
	l, err := s.st.SetKeyLimits(kid, store.KeyLimitsInput{Team: &team})
	if err != nil {
		apierr.Write(w, apierr.BadRequest, err.Error())
		return
	}
	s.auth.Invalidate()
	writeJSON(w, 200, map[string]any{"key": kid, "limits": l})
}

// keyLimitsAPI is GET|PUT /v1/admin/keys/{id}/limits.
func (s *Server) keyLimitsAPI(w http.ResponseWriter, r *http.Request, id int64) {
	k, err := s.st.KeyByID(id)
	if errors.Is(err, sql.ErrNoRows) {
		apierr.Write(w, apierr.NotFound, "no key with id "+strconv.FormatInt(id, 10))
		return
	}
	if err != nil {
		apierr.Write(w, apierr.Internal, "key query failed")
		return
	}
	switch r.Method {
	case http.MethodGet:
	case http.MethodPut, http.MethodPatch:
		body, ok := readBody(w, r, 4<<10, apierr.Write)
		if !ok {
			return
		}
		var in store.KeyLimitsInput
		if err := decodeStrict(body, &in); err != nil {
			apierr.Write(w, apierr.BadRequest, "body: "+err.Error())
			return
		}
		if _, err := s.st.SetKeyLimits(id, in); err != nil {
			apierr.Write(w, apierr.BadRequest, err.Error())
			return
		}
		s.auth.Invalidate()
	default:
		notAllowed(w, "GET, PUT", false)
		return
	}
	l, err := s.st.KeyLimitsOf(id)
	if err != nil {
		apierr.Write(w, apierr.Internal, "limits query failed")
		return
	}
	ks, ts, err := s.st.KeyBudget(id, k.Name, time.Now())
	if err != nil {
		apierr.Write(w, apierr.Internal, "budget query failed")
		return
	}
	writeJSON(w, 200, map[string]any{"key": id, "owner": k.Owner, "limits": l, "budget": ks, "teamBudget": ts,
		"tokensLastMinute": s.auth.TokensLastMinute(k.Name)})
}

// budgetReport writes the spend of owner's keys and teams (?period= to report every row in that period's window).
func (s *Server) budgetReport(w http.ResponseWriter, r *http.Request, owner int64) {
	period := r.URL.Query().Get("period")
	keys, teams, err := s.st.BudgetReport(owner, period, time.Now())
	if err != nil {
		if !store.ValidPeriod(period) {
			apierr.Write(w, apierr.BadRequest, err.Error())
			return
		}
		apierr.Write(w, apierr.Internal, "budget query failed")
		return
	}
	writeJSON(w, 200, map[string]any{"owner": owner, "period": period, "keys": keys, "teams": teams})
}

// alertsAPI is GET|PUT /v1/admin/owners/{id}/alerts.
func (s *Server) alertsAPI(w http.ResponseWriter, r *http.Request, owner int64) {
	switch r.Method {
	case http.MethodGet:
	case http.MethodPut:
		body, ok := readBody(w, r, 8<<10, apierr.Write)
		if !ok {
			return
		}
		var in struct {
			Thresholds []int   `json:"thresholds"`
			WebhookURL *string `json:"webhookUrl"`
			Format     *string `json:"format"`
			Enabled    *bool   `json:"enabled"`
		}
		if err := decodeStrict(body, &in); err != nil {
			apierr.Write(w, apierr.BadRequest, "body: "+err.Error())
			return
		}
		c, err := s.st.AlertConfigOf(owner)
		if err != nil {
			apierr.Write(w, apierr.Internal, "alerts query failed")
			return
		}
		if in.Thresholds != nil {
			c.Thresholds = in.Thresholds
		}
		if in.WebhookURL != nil {
			u := strings.TrimSpace(*in.WebhookURL)
			if u != "" {
				if err := validateWebhookURL(r.Context(), u, s.cfg.Alerts.AllowPrivateWebhooks); err != nil {
					apierr.Write(w, apierr.BadRequest, "webhookUrl: "+err.Error())
					return
				}
			}
			c.WebhookURL = u
		}
		if in.Format != nil {
			c.Format = *in.Format
		}
		if in.Enabled != nil {
			c.Enabled = *in.Enabled
		}
		if _, err := s.st.SetAlertConfig(c); err != nil {
			apierr.Write(w, apierr.BadRequest, err.Error())
			return
		}
	default:
		notAllowed(w, "GET, PUT", false)
		return
	}
	c, err := s.st.AlertConfigOf(owner)
	if err != nil {
		apierr.Write(w, apierr.Internal, "alerts query failed")
		return
	}
	writeJSON(w, 200, map[string]any{"alerts": alertJSON(c)})
}

// alertJSON shows the config with the webhook URL's path and query masked (they often carry a secret token).
func alertJSON(c store.AlertConfig) map[string]any {
	return map[string]any{"owner": c.Owner, "thresholds": c.Thresholds, "webhookUrl": maskURL(c.WebhookURL), "webhookSet": c.WebhookURL != "",
		"format": c.Format, "enabled": c.Enabled}
}

// ownerBudgetAPI serves the owner-scoped GET /v1/teams and GET /v1/budget for client keys (their own owner only;
// ?owner= is honoured for the admin key alone).
func (s *Server) ownerBudgetAPI(w http.ResponseWriter, r *http.Request, p *auth.Principal, path string) {
	if r.Method != http.MethodGet {
		notAllowed(w, "GET", false)
		return
	}
	owner, ok := s.ownerScope(w, r, p)
	if !ok {
		return
	}
	if path == "/v1/teams" {
		s.writeTeams(w, owner)
		return
	}
	s.budgetReport(w, r, owner)
}
