// SPDX-License-Identifier: Apache-2.0

package server

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/jsonobj"
	"kinherd.dev/hub/server/internal/nodes"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

// Token limits and teams (docs/SERVER.md, "Budgets, teams and alerts"): counting what a run used, and the admin and
// owner API of teams and key limits. Spend caps in credits are in budget.go.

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
// the node's report, or the hub's estimate marked as such, in the answer. nodeOwner is the owner of the node that
// served it (-1 when unknown: treated as another owner's).
func (s *Server) countUsage(p *auth.Principal, nodeOwner int64, ri *reqInfo, res nodes.Routed, out *routed) {
	if out == nil || out.obj == nil {
		return
	}
	if out.status != 200 && ri != nil && ri.begun { // the node's own error ended a stream that had begun
		res.Usage = usageOf(res, out.obj)
		s.countPartialUsage(p, nodeOwner, ri, res)
		return
	}
	u, estimated := usageOf(res, out.obj), false
	if (u == nil || u.Total() == 0) && ri != nil && ri.estimate != nil && out.status == 200 { // a chat node that reports no usage, or 0/0
		u, estimated = ri.estimate(out.obj), true
	}
	if ri != nil && ri.tokenFloor > 0 && out.status == 200 { // sealed text runs: never below the floor (sealed.go)
		f := withTokenFloor(u, ri.tokenFloor)
		estimated = estimated || u == nil || *f != *u
		u = f
	}
	if u == nil {
		return
	}
	s.auth.RecordTokens(p, s.tokensToCount(p, nodeOwner, u))
	s.metrics.Tokens(res.Node, u, estimated)
	usage := map[string]any{"input_tokens": u.InputTokens, "output_tokens": u.OutputTokens, "total_tokens": u.Total()}
	if estimated {
		usage["estimated"] = true
	}
	out.obj.Set("usage", usage)
}

// countPartialUsage counts a run that failed after the node started on it (cancelled by the caller, timed out,
// lost mid-stream, or ended by the node's own error after the text had begun): the larger of what the node reported (it
// may send its count after a cancel) and the caller's estimate, part by part. Runs without an estimate (vision models)
// count only what the node reported.
func (s *Server) countPartialUsage(p *auth.Principal, nodeOwner int64, ri *reqInfo, res nodes.Routed) {
	var u *protocol.Usage
	estimated := false
	if res.Usage.Valid() {
		c := *res.Usage
		u = &c
	}
	if ri != nil && ri.estimate != nil {
		if e := ri.estimate(nil); e.Valid() {
			estimated = u == nil || e.InputTokens > u.InputTokens || e.OutputTokens > u.OutputTokens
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
	s.metrics.Tokens(res.Node, u, estimated)
}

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
			if err := jsonobj.DecodeStrict(body, &in); err != nil {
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
			if err := jsonobj.DecodeStrict(body, &in); err != nil {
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
		if err := jsonobj.DecodeStrict(body, &in); err != nil {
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
