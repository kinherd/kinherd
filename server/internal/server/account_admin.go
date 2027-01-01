// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/store"
)

// The operator's account controls (docs/ACCOUNTS.md, "Operator controls"). The JSON API under /v1/admin/accounts
// and the /admin/accounts dashboard both call the functions below, so a change does the same thing and writes the
// same "admin" account event whichever way it was made.

// inputError is a refusal caused by the request (400), not by the hub.
type inputError struct{ error }

func badInput(err error) error { return inputError{err} }

// Upper bounds for operator input.
const (
	maxLimitValue    = 1_000_000_000
	maxInviteNote    = 120
	maxInviteDays    = 90
	defaultInviteTTL = 7
	maxAccountsPage  = 1000
	maxMonthlyBytes  = 1 << 50
)

func (s *Server) adminEvent(owner int64, event, ip, detail string) {
	if err := s.st.LogAccountEvent(owner, "admin", event, s.storedIP(ip), detail); err != nil {
		slog.Error("account event", "event", event, "err", err)
	}
}

// accountPolicy is the registration policy and account cap in effect.
func (s *Server) accountPolicy() (string, int) {
	return s.st.RegistrationPolicy(s.cfg.Accounts.Registration), s.st.MaxAccounts(s.cfg.Accounts.MaxAccounts)
}

// setAccountPolicy stores a new policy and/or cap ("" and 0 keep the current one).
func (s *Server) setAccountPolicy(ip, registration string, maxAccounts int) error {
	if registration == "" && maxAccounts == 0 {
		return badInput(errors.New("give registration and/or maxAccounts"))
	}
	if err := s.st.SetAccountPolicy(registration, maxAccounts); err != nil {
		return badInput(err)
	}
	var parts []string
	if registration != "" {
		parts = append(parts, registration)
	}
	if maxAccounts != 0 {
		parts = append(parts, "max "+strconv.Itoa(maxAccounts))
	}
	s.adminEvent(0, "policy-changed", ip, strings.Join(parts, ", "))
	return nil
}

// createAccountInvite makes an invite valid for days days and uses registrations, for any handle or only for handle
// when one is given (then single use). The code is returned once.
func (s *Server) createAccountInvite(ip, note string, days, uses int, handle string) (store.Invite, string, error) {
	note = strings.TrimSpace(note)
	if len(note) > maxInviteNote {
		return store.Invite{}, "", badInput(errors.New("note: at most 120 characters"))
	}
	if days < 1 || days > maxInviteDays {
		return store.Invite{}, "", badInput(errors.New("days: 1..90"))
	}
	inv, code, err := s.st.CreatePinnedInvite(note, time.Duration(days)*24*time.Hour, uses, strings.TrimSpace(handle))
	if errors.Is(err, store.ErrHandleTaken) {
		return store.Invite{}, "", err
	}
	if err != nil {
		return store.Invite{}, "", badInput(err)
	}
	detail := strconv.FormatInt(inv.ID, 10) + " " + inv.Note
	if inv.Handle != "" {
		detail += " (for " + inv.Handle + ")"
	}
	s.adminEvent(0, "invite-created", ip, detail)
	return inv, code, nil
}

// inviteLink is the registration URL for an invite code ("" without publicBase).
func (s *Server) inviteLink(code string) string {
	if s.cfg.PublicBase == "" {
		return ""
	}
	return s.cfg.PublicBase + "/account/register?invite=" + code
}

func (s *Server) revokeAccountInvite(ip string, id int64) error {
	if err := s.st.RevokeInvite(id); err != nil {
		return err
	}
	s.adminEvent(0, "invite-revoked", ip, strconv.FormatInt(id, 10))
	return nil
}

// setAccountLimits replaces account uid's limits.
func (s *Server) setAccountLimits(ip string, uid int64, l store.Limits) (store.User, error) {
	u, err := s.st.User(uid)
	if err != nil {
		return store.User{}, err
	}
	for _, v := range []int{l.MaxKeys, l.MaxNodes, l.RatePerMin, l.DailyQuota, l.MaxInFlight} {
		if v < 0 || v > maxLimitValue {
			return store.User{}, badInput(errors.New("limits: 0..1000000000"))
		}
	}
	if l.MonthlyBytes < 0 || l.MonthlyBytes > maxMonthlyBytes {
		return store.User{}, badInput(errors.New("monthlyBytes: 0 (no cap) to 1125899906842624 (1 PiB)"))
	}
	if err := s.st.SetAccountLimits(u.Owner, l); err != nil {
		return store.User{}, badInput(err)
	}
	s.auth.Invalidate() // keys pick up the new caps at once
	s.adminEvent(u.Owner, "limits-changed", ip, strconv.Itoa(l.MaxKeys)+" keys, "+strconv.Itoa(l.MaxNodes)+" devices, "+
		strconv.Itoa(l.RatePerMin)+"/min, "+strconv.Itoa(l.DailyQuota)+"/day, "+strconv.FormatInt(l.MonthlyBytes, 10)+" bytes/month, "+
		strconv.Itoa(l.MaxInFlight)+" in flight")
	return u, nil
}

// setAccountEnabled disables (signed out everywhere, keys off, devices disconnected now) or enables account uid.
// It returns the account and the number of keys turned off or back on.
func (s *Server) setAccountEnabled(ip string, uid int64, enabled bool) (store.User, int, error) {
	u, err := s.st.User(uid)
	if err != nil {
		return store.User{}, 0, err
	}
	status, verb := store.UserDisabled, "disabled"
	if enabled {
		status, verb = store.UserActive, "enabled"
	}
	if err := s.st.SetUserStatus(uid, status); err != nil {
		return store.User{}, 0, err
	}
	n, err := s.st.SetOwnerKeysEnabled(u.Owner, enabled)
	if err != nil {
		return store.User{}, 0, err
	}
	s.auth.Invalidate()
	if !enabled { // its devices go offline now, not at the next revalidation
		if keys, err := s.st.OwnerKeys(u.Owner, false); err == nil {
			for _, k := range keys {
				if k.Kind == store.KindNode {
					s.nodes.DisconnectKey(k.ID)
				}
			}
		}
	}
	s.adminEvent(u.Owner, "account-"+verb, ip, strconv.Itoa(n)+" key(s)")
	typ := EventAccountDisabled
	if enabled {
		typ = EventAccountEnabled
	}
	s.accountEvent(typ, u.Owner, uid, &n)
	u.Status = status
	return u, n, nil
}

// deleteAccount deletes account uid (store.DeleteAccount) once confirm equals its handle, and closes the sessions of
// its revoked keys.
func (s *Server) deleteAccount(ip string, uid int64, confirm string) (store.User, int, error) {
	var paired []store.Key // its paired nodes, read before the delete removes their approvals
	if u, err := s.st.User(uid); err == nil {
		if keys, err := s.st.OwnerKeys(u.Owner, false); err == nil {
			for _, k := range keys {
				if pk, ok := s.pairedNode(k.ID); ok {
					paired = append(paired, pk)
				}
			}
		}
	}
	u, revoked, err := s.st.DeleteAccount(uid, confirm, "admin", s.storedIP(ip))
	if errors.Is(err, store.ErrConfirmHandle) {
		return store.User{}, 0, badInput(err)
	}
	if err != nil {
		return store.User{}, 0, err
	}
	s.auth.Invalidate()
	for _, id := range revoked {
		s.nodes.RevokeKey(id)
	}
	for _, k := range paired {
		s.nodeEvent(EventNodeRemoved, k)
	}
	n := len(revoked)
	s.accountEvent(EventAccountDeleted, u.Owner, uid, &n)
	return u, n, nil
}

// --- JSON API ---

// writeAccountErr answers err from one of the functions above.
func writeAccountErr(w http.ResponseWriter, err error) {
	var in inputError
	switch {
	case errors.As(err, &in):
		apierr.Write(w, apierr.BadRequest, in.Error())
	case errors.Is(err, store.ErrNoUser):
		apierr.Write(w, apierr.NotFound, "no such account")
	case errors.Is(err, store.ErrNoInvite):
		apierr.Write(w, apierr.NotFound, err.Error())
	case errors.Is(err, store.ErrHandleTaken):
		apierr.Write(w, apierr.Conflict, err.Error())
	default:
		slog.Error("admin accounts", "err", err)
		apierr.Write(w, apierr.Internal, "the accounts could not be read or changed")
	}
}

// readStrict reads a small JSON body into v, refusing unknown fields and trailing data.
func readStrict(w http.ResponseWriter, r *http.Request, v any) bool {
	body, ok := readBody(w, r, 4<<10, apierr.Write)
	if !ok {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		apierr.Write(w, apierr.BadRequest, "body: "+err.Error())
		return false
	}
	if dec.More() {
		apierr.Write(w, apierr.BadRequest, "body: one JSON object only")
		return false
	}
	return true
}

type inviteJSON struct {
	store.Invite
	State string `json:"state"` // active, used, revoked, expired
}

func inviteState(i store.Invite, now time.Time) inviteJSON {
	st := "active"
	switch {
	case i.RevokedAt != nil:
		st = "revoked"
	case i.UsesLeft == 0:
		st = "used"
	case !now.Before(i.ExpiresAt):
		st = "expired"
	}
	return inviteJSON{i, st}
}

// adminAccounts serves (admin key only, checked by the dispatcher):
//
//	GET    /v1/admin/accounts?limit=&offset=     accounts with passkey, key and node counts, limits and last seen
//	GET    /v1/admin/accounts/policy             {"registration","maxAccounts","accounts"}
//	PUT    /v1/admin/accounts/policy             {"registration"?,"maxAccounts"?}
//	GET    /v1/admin/accounts/invites            invites with their state
//	POST   /v1/admin/accounts/invites            {"note"?,"days"?,"handle"?} → 201 {"invite","code","link"} (single use,
//	                                             shown once; with "handle", registration must use exactly that handle)
//	DELETE /v1/admin/accounts/invites/{id}       revoke
//	PUT    /v1/admin/accounts/{id}/limits        {"maxKeys","maxNodes","ratePerMin","dailyQuota"}
//	POST   /v1/admin/accounts/{id}/disable, …/enable
//	DELETE /v1/admin/accounts/{id}               {"confirm":"<handle>"}
//	GET    /v1/admin/accounts/{id}/export        the aigw-export-v1 file (?history=0 leaves out usage and events)
//	POST   /v1/admin/accounts/{id}/enrolment     a new one-time passkey enrolment code (replaces unused ones)
//
// {id} is the account's owner id ("owner" in the list), as everywhere else under /v1/admin. Every route checks the
// method before it looks the account up, and a missing account, the operator (owner 1) and an owner without a
// sign-in all answer the same 404.
func (s *Server) adminAccounts(w http.ResponseWriter, r *http.Request, path string) {
	ip := info(r).ip
	parts := strings.Split(strings.TrimPrefix(path, "/accounts"), "/")[1:] // "" → [], "/x/y" → [x y]
	unknown := func() { apierr.Write(w, apierr.NotFound, "unknown endpoint "+trunc(r.URL.Path, 80)) }
	switch {
	case len(parts) == 0:
		if r.Method != http.MethodGet {
			notAllowed(w, "GET", false)
			return
		}
		q := r.URL.Query()
		limit, _ := strconv.Atoi(q.Get("limit"))
		offset, _ := strconv.Atoi(q.Get("offset"))
		if limit <= 0 || limit > maxAccountsPage {
			limit = 100
		}
		if offset < 0 {
			offset = 0
		}
		list, total, err := s.st.AccountsPage(limit, offset)
		if err != nil {
			writeAccountErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"accounts": list, "total": total, "limit": limit, "offset": offset})
	case len(parts) == 1 && parts[0] == "policy":
		switch r.Method {
		case http.MethodGet:
		case http.MethodPut:
			var in struct {
				Registration string `json:"registration"`
				MaxAccounts  int    `json:"maxAccounts"`
			}
			if !readStrict(w, r, &in) {
				return
			}
			if in.MaxAccounts < 0 {
				apierr.Write(w, apierr.BadRequest, "maxAccounts: 1.."+strconv.Itoa(store.MaxAccountsLimit))
				return
			}
			if err := s.setAccountPolicy(ip, in.Registration, in.MaxAccounts); err != nil {
				writeAccountErr(w, err)
				return
			}
		default:
			notAllowed(w, "GET, PUT", false)
			return
		}
		reg, max := s.accountPolicy()
		n, err := s.st.AccountCount()
		if err != nil {
			writeAccountErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"registration": reg, "maxAccounts": max, "accounts": n})
	case len(parts) == 1 && parts[0] == "invites":
		switch r.Method {
		case http.MethodGet:
			list, err := s.st.Invites()
			if err != nil {
				writeAccountErr(w, err)
				return
			}
			now := time.Now()
			out := make([]inviteJSON, 0, len(list))
			for _, i := range list {
				out = append(out, inviteState(i, now))
			}
			writeJSON(w, 200, map[string]any{"invites": out})
		case http.MethodPost:
			in := struct {
				Note   string `json:"note"`
				Days   int    `json:"days"`
				Handle string `json:"handle"`
			}{Days: defaultInviteTTL}
			if !readStrict(w, r, &in) {
				return
			}
			inv, code, err := s.createAccountInvite(ip, in.Note, in.Days, 1, in.Handle)
			if err != nil {
				writeAccountErr(w, err)
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			writeJSON(w, 201, map[string]any{"invite": inviteState(inv, time.Now()), "code": code, "link": s.inviteLink(code),
				"note": "send the link now: only the code's hash is kept and it cannot be shown again"})
		default:
			notAllowed(w, "GET, POST", false)
		}
	case len(parts) == 2 && parts[0] == "invites":
		id, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil || id <= 0 {
			unknown()
			return
		}
		if r.Method != http.MethodDelete {
			notAllowed(w, "DELETE", false)
			return
		}
		if err := s.revokeAccountInvite(ip, id); err != nil {
			writeAccountErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true})
	case len(parts) == 1 || len(parts) == 2:
		owner, err := strconv.ParseInt(parts[0], 10, 64)
		if err != nil || owner <= 0 {
			unknown()
			return
		}
		action := ""
		if len(parts) == 2 {
			action = parts[1]
		}
		method := map[string]string{"": http.MethodDelete, "limits": http.MethodPut, "disable": http.MethodPost, "enable": http.MethodPost,
			"export": http.MethodGet, "enrolment": http.MethodPost}
		want, ok := method[action]
		if !ok {
			unknown()
			return
		}
		if r.Method != want {
			notAllowed(w, want, false)
			return
		}
		u, err := s.st.UserByOwner(owner) // the operator (owner 1) and owners without a sign-in are not accounts
		if err != nil {
			writeAccountErr(w, err)
			return
		}
		uid := u.ID
		switch action {
		case "":
			var in struct {
				Confirm string `json:"confirm"`
			}
			if !readStrict(w, r, &in) {
				return
			}
			u, n, err := s.deleteAccount(ip, uid, in.Confirm)
			if err != nil {
				writeAccountErr(w, err)
				return
			}
			writeJSON(w, 200, map[string]any{"ok": true, "account": map[string]any{"id": u.ID, "owner": u.Owner, "handle": u.Handle}, "revokedKeys": n})
		case "limits":
			var in struct {
				MaxKeys    *int `json:"maxKeys"`
				MaxNodes   *int `json:"maxNodes"`
				RatePerMin *int `json:"ratePerMin"`
				DailyQuota *int `json:"dailyQuota"`
				// optional: absent keeps the current cap
				MonthlyBytes *int64 `json:"monthlyBytes"`
				MaxInFlight  *int   `json:"maxInFlight"`
			}
			if !readStrict(w, r, &in) {
				return
			}
			if in.MaxKeys == nil || in.MaxNodes == nil || in.RatePerMin == nil || in.DailyQuota == nil {
				apierr.Write(w, apierr.BadRequest, "give maxKeys, maxNodes, ratePerMin and dailyQuota")
				return
			}
			cur, ok := s.st.AccountLimits(owner)
			if !ok { // the caps the request leaves out would be stored as 0, no cap
				writeAccountErr(w, errLimitsUnreadable)
				return
			}
			l := store.Limits{MaxKeys: *in.MaxKeys, MaxNodes: *in.MaxNodes, RatePerMin: *in.RatePerMin, DailyQuota: *in.DailyQuota,
				MonthlyBytes: cur.MonthlyBytes, MaxInFlight: cur.MaxInFlight}
			if in.MonthlyBytes != nil {
				l.MonthlyBytes = *in.MonthlyBytes
			}
			if in.MaxInFlight != nil {
				l.MaxInFlight = *in.MaxInFlight
			}
			u, err := s.setAccountLimits(ip, uid, l)
			if err != nil {
				writeAccountErr(w, err)
				return
			}
			writeJSON(w, 200, map[string]any{"account": u, "limits": l})
		case "disable", "enable":
			u, n, err := s.setAccountEnabled(ip, uid, action == "enable")
			if err != nil {
				writeAccountErr(w, err)
				return
			}
			writeJSON(w, 200, map[string]any{"account": u, "keys": n})
		case "export": // export.go
			s.adminExport(w, r, u)
		case "enrolment": // export.go
			s.adminEnrolment(w, r, u)
		}
	default:
		unknown()
	}
}
