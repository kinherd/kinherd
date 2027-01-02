// SPDX-License-Identifier: Apache-2.0

package server

import (
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/jsonobj"
	"kinherd.dev/hub/server/internal/nodes"
	"kinherd.dev/hub/server/internal/store"
)

// adminAPI serves /v1/admin/* (the admin key, or an operator key with the scope; checked by the dispatcher):
//
//	GET    /v1/admin/keys                 list keys (?all=1 includes revoked)
//	POST   /v1/admin/keys                 {"name","kind","scopes","ratePerMinute","dailyQuota"} → 201 {"key":…,"secret":"sk-aigw-…"} (shown once)
//	DELETE /v1/admin/keys/{id}            revoke
//	POST   /v1/admin/keys/{id}/revoke     revoke
//	GET    /v1/admin/usage?days=7&owner=&by=owner   per day × key × model, or per day × owner (by=owner)
//	GET    /v1/admin/events?after=&limit=           the event outbox as a pull feed (events.go)
//	GET    /v1/admin/audit?limit=&offset=&key=&model=
//	GET    /v1/admin/recipes, POST (signed YAML/JSON), POST /match, GET|DELETE /{id}[/{version}]   (docs/RECIPES.md)
//	GET    /v1/admin/trust, POST (a signed trust update)                                          (docs/RECIPES.md)
//	POST   /v1/admin/trust/repair         {"fromSerial","resetConfiguredRecord"}                  (trust.go)
//	GET    /v1/admin/revocations, POST (a signed revocation list)                                 (docs/REVOCATION.md)
//	GET    /v1/admin/packages, POST (tar/zip/multipart), GET|DELETE /{id}/{version}             (docs/RECIPES.md)
//	GET    /v1/admin/releases, POST|DELETE /{release}, POST /{release}/latest                     (docs/UPDATES.md)
//	GET    /v1/admin/pairings, POST {"name"?,"ttlMin"?}, DELETE /{id}                          (docs/PAIRING.md)
//	GET    /v1/admin/approvals, POST /{keyId}/approve|reject; GET /v1/admin/device-auth?userCode=, POST /{id}/approve|deny
//	GET    /v1/admin/tickets, POST /rotate                                                        (direct.go)
//	PATCH  /v1/admin/keys/{id}            {"owner"?,"routing"?,"maxPrice"?,"clearMaxPrice"?}
//	GET    /v1/admin/owners, POST {"name"}, GET /{id}, POST /{id}/grant {"credits","memo"?,"ref"?}, POST /{id}/keys
//	GET    /v1/admin/market, PUT {"feePercent"}
//	*      /v1/admin/credits[/…]          (docs/CREDITS.md, credits_admin.go)
//	*      /v1/admin/accounts[/policy|/invites[/{id}]|/{id}[/limits|/disable|/enable|/export|/enrolment]] (account_admin.go)
//	POST   /v1/admin/import               an aigw-export-v1 file → 201 the new account, its re-issued keys, an enrolment code (export.go)
//	GET    /v1/admin/probes               stored device probes' metadata (probes.go, routed by the dispatcher)
//	*      /v1/admin/owners/{id}/teams[/{team}[/keys/{key}]], …/budget, …/alerts, /v1/admin/keys/{id}/limits (limits.go)
func (s *Server) adminAPI(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/admin"), "/")
	switch {
	case path == "/recipes" || strings.HasPrefix(path, "/recipes/"):
		s.adminRecipes(w, r, strings.TrimPrefix(path, "/recipes"))
	case path == "/trust":
		s.adminTrust(w, r)
	case path == "/trust/repair":
		s.adminTrustRepair(w, r)
	case path == "/revocations":
		s.adminRevocations(w, r) // revocations.go
	case path == "/packages" || strings.HasPrefix(path, "/packages/"):
		s.adminPackages(w, r, strings.TrimPrefix(path, "/packages"))
	case path == "/releases" || strings.HasPrefix(path, "/releases/"):
		s.adminReleases(w, r, strings.TrimPrefix(path, "/releases"))
	case path == "/approvals" || strings.HasPrefix(path, "/approvals/") || path == "/device-auth" || strings.HasPrefix(path, "/device-auth/"):
		s.adminApprovals(w, r, path)
	case path == "/tickets" || strings.HasPrefix(path, "/tickets/"):
		s.adminTickets(w, r, strings.TrimPrefix(path, "/tickets"))
	case path == "/pairings" || strings.HasPrefix(path, "/pairings/"):
		s.adminPairings(w, r, strings.TrimPrefix(path, "/pairings"))
	case path == "/accounts" || strings.HasPrefix(path, "/accounts/"): // account_admin.go
		s.adminAccounts(w, r, path)
	case path == "/import": // export.go
		s.adminImport(w, r)
	case budgetPath(path): // limits.go: teams, key limits, spend report, alerts
		s.adminBudget(w, r, path)
	case path == "/keys":
		switch r.Method {
		case http.MethodGet:
			keys, err := s.st.ListKeys(r.URL.Query().Get("all") == "1")
			if err != nil {
				apierr.Write(w, apierr.Internal, "listing keys failed")
				return
			}
			writeJSON(w, 200, map[string]any{"keys": keys})
		case http.MethodPost:
			body, ok := readBody(w, r, 64<<10, apierr.Write)
			if !ok {
				return
			}
			var nk store.NewKey
			if err := jsonobj.DecodeStrict(body, &nk); err != nil {
				apierr.Write(w, apierr.BadRequest, "body: "+err.Error())
				return
			}
			s.createKey(w, nk)
		default:
			notAllowed(w, "GET, POST", false)
		}
	case path == "/credits" || strings.HasPrefix(path, "/credits/"): // credits_admin.go
		s.adminCredits(w, r, strings.TrimPrefix(path, "/credits"))
	case path == "/market" || path == "/owners" || strings.HasPrefix(path, "/owners/"):
		s.adminMarket(w, r, path)
	case strings.HasPrefix(path, "/keys/") && r.Method == http.MethodPatch:
		id, err := strconv.ParseInt(strings.TrimPrefix(path, "/keys/"), 10, 64)
		if err != nil {
			apierr.Write(w, apierr.NotFound, "unknown endpoint "+trunc(r.URL.Path, 80))
			return
		}
		body, ok := readBody(w, r, 4<<10, apierr.Write)
		if !ok {
			return
		}
		var u store.KeyMarket
		if err := jsonobj.DecodeStrict(body, &u); err != nil {
			apierr.Write(w, apierr.BadRequest, "body: "+err.Error())
			return
		}
		k, err := s.st.UpdateKeyMarket(id, u)
		if errors.Is(err, sql.ErrNoRows) {
			apierr.Write(w, apierr.NotFound, "no key with id "+strconv.FormatInt(id, 10))
			return
		}
		if err != nil {
			apierr.Write(w, apierr.BadRequest, err.Error())
			return
		}
		s.auth.Invalidate()
		s.invalidateMarketCache()
		writeJSON(w, 200, map[string]any{"key": k})
	case strings.HasPrefix(path, "/keys/"):
		rest := strings.TrimPrefix(path, "/keys/")
		idStr, action, _ := strings.Cut(rest, "/")
		id, err := strconv.ParseInt(idStr, 10, 64)
		if err != nil || (action != "" && action != "revoke") {
			apierr.Write(w, apierr.NotFound, "unknown endpoint "+trunc(r.URL.Path, 80))
			return
		}
		if (action == "" && r.Method != http.MethodDelete) || (action == "revoke" && r.Method != http.MethodPost) {
			if action == "" {
				notAllowed(w, "DELETE", false)
			} else {
				notAllowed(w, "POST", false)
			}
			return
		}
		if err := s.revoke(id); err != nil {
			apierr.Write(w, apierr.NotFound, "no active key with id "+idStr)
			return
		}
		k, _ := s.st.KeyByID(id)
		writeJSON(w, 200, map[string]any{"ok": true, "key": k})
	case path == "/usage":
		if r.Method != http.MethodGet {
			notAllowed(w, "GET", false)
			return
		}
		s.adminUsage(w, r)
	case path == "/events":
		s.adminEvents(w, r)
	case path == "/audit":
		if r.Method != http.MethodGet {
			notAllowed(w, "GET", false)
			return
		}
		q := r.URL.Query()
		limit, _ := strconv.Atoi(q.Get("limit"))
		offset, _ := strconv.Atoi(q.Get("offset"))
		if limit <= 0 || limit > 1000 {
			limit = 100
		}
		if offset < 0 {
			offset = 0
		}
		e, total, err := s.st.AuditPage(limit, offset, q.Get("key"), q.Get("model"))
		if err != nil {
			apierr.Write(w, apierr.Internal, "audit query failed")
			return
		}
		writeJSON(w, 200, map[string]any{"entries": e, "total": total, "limit": limit, "offset": offset})
	default:
		apierr.Write(w, apierr.NotFound, "unknown endpoint "+trunc(r.URL.Path, 80))
	}
}

// createKey answers 201 with a new key and its secret (shown once).
func (s *Server) createKey(w http.ResponseWriter, nk store.NewKey) {
	k, secret, err := s.st.CreateKey(s.cfg.KeyPepper, nk)
	if errors.Is(err, store.ErrNameTaken) {
		apierr.Write(w, apierr.Conflict, err.Error())
		return
	}
	if err != nil {
		apierr.Write(w, apierr.BadRequest, err.Error())
		return
	}
	s.nodePaired(k.ID)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 201, map[string]any{"key": k, "secret": secret,
		"note": "store the secret now: only its hash is kept and it cannot be shown again"})
}

// revoke disables a key at once: the auth cache is dropped, and node sessions using it (attached or still in
// their handshake) are closed and can never attach again.
func (s *Server) revoke(id int64) error {
	node, paired := s.pairedNode(id)
	if err := s.st.RevokeKey(id); err != nil {
		return err
	}
	s.revoked(id, node, paired)
	return nil
}

// revoked is the rest of revoke once the store has revoked key id: node is pairedNode(id) as read before the revoke.
func (s *Server) revoked(id int64, node store.Key, paired bool) {
	s.auth.Invalidate()
	s.nodes.RevokeKey(id)
	s.forgetShown(id)
	if paired {
		s.nodeEvent(EventNodeRemoved, node)
	}
}

// keyActive is what the store says about a node key, for its long-lived sessions: a key that is gone counts as revoked, and
// a transient database error as active, which keeps the session.
func (s *Server) keyActive(id int64) nodes.KeyState {
	k, err := s.st.KeyByID(id)
	switch {
	case errors.Is(err, sql.ErrNoRows) || err == nil && k.RevokedAt != nil:
		return nodes.KeyRevoked
	case err == nil && !k.Enabled:
		return nodes.KeyDisabled
	}
	return nodes.KeyActive
}

func sinceDay(days int) string {
	if days <= 0 || days > 366 {
		days = 7
	}
	return store.Day(time.Now().AddDate(0, 0, -(days - 1)))
}

// adminUsage answers GET /v1/admin/usage: ?days= (1..366, default 7), ?owner= (one account's keys only) and
// ?by=owner (totals per owner and day instead of rows per key and model). "truncated" says that the answer has the most
// rows it can have: older or smaller ones may be missing.
func (s *Server) adminUsage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	days, _ := strconv.Atoi(q.Get("days"))
	owner := store.AllOwners
	if v := q.Get("owner"); v != "" {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil || id < 0 {
			apierr.Write(w, apierr.BadRequest, "owner: an owner id")
			return
		}
		owner = id
	}
	var rows any
	var full bool
	var err error
	switch q.Get("by") {
	case "":
		var u []store.Usage
		u, err = s.st.UsageOf(sinceDay(days), owner)
		rows, full = u, len(u) == store.MaxUsageRows
	case "owner":
		var u []store.OwnerUsage
		u, err = s.st.OwnerUsageSince(sinceDay(days), "", owner)
		rows, full = u, len(u) == store.MaxOwnerUsageRows
	default:
		apierr.Write(w, apierr.BadRequest, `by: "owner" or absent`)
		return
	}
	if err != nil {
		apierr.Write(w, apierr.Internal, "usage query failed")
		return
	}
	ans := map[string]any{"usage": rows}
	if full {
		ans["truncated"] = true
	}
	writeJSON(w, 200, ans)
}
