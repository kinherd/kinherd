// SPDX-License-Identifier: Apache-2.0

package server

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/store"
)

// /admin/accounts: the operator's controls over self-service accounts (docs/ACCOUNTS.md): registration policy and
// account cap, invites, accounts (limits, disable/enable, delete) and the account events log. Each change calls the
// same function as the JSON API (account_admin.go), which writes the "admin" event.
func (d *dashboard) accounts(w http.ResponseWriter, r *http.Request, path string, data map[string]any) {
	s := d.s
	st := s.st
	ip := info(r).ip
	post := r.Method == http.MethodPost
	back := func() { http.Redirect(w, r, "/admin/accounts", http.StatusSeeOther) }
	switch {
	case path == "/admin/accounts/policy" && post:
		max, _ := strconv.Atoi(r.PostFormValue("maxAccounts"))
		if err := s.setAccountPolicy(ip, r.PostFormValue("registration"), max); err != nil {
			data["Error"] = err.Error()
			break
		}
		back()
		return
	case path == "/admin/accounts/invites" && post:
		days, _ := strconv.Atoi(r.PostFormValue("days"))
		uses, _ := strconv.Atoi(r.PostFormValue("uses"))
		if days == 0 {
			days = defaultInviteTTL
		}
		if uses == 0 {
			uses = 1
		}
		_, code, err := s.createAccountInvite(ip, r.PostFormValue("note"), days, uses, "")
		if err != nil {
			data["Error"] = err.Error()
			break
		}
		data["InviteLink"] = s.inviteLink(code)
	case strings.HasPrefix(path, "/admin/accounts/invites/") && strings.HasSuffix(path, "/revoke") && post:
		id, _ := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(path, "/admin/accounts/invites/"), "/revoke"), 10, 64)
		if err := s.revokeAccountInvite(ip, id); err != nil {
			data["Error"] = err.Error()
			break
		}
		back()
		return
	case strings.HasPrefix(path, "/admin/accounts/") && post:
		parts := strings.Split(strings.TrimPrefix(path, "/admin/accounts/"), "/")
		uid, err := strconv.ParseInt(parts[0], 10, 64)
		if err != nil || len(parts) != 2 {
			http.NotFound(w, r)
			return
		}
		switch parts[1] {
		case "disable", "enable":
			_, _, err = s.setAccountEnabled(ip, uid, parts[1] == "enable")
		case "limits":
			num := func(k string) int { v, _ := strconv.Atoi(r.PostFormValue(k)); return v }
			l := store.Limits{MaxKeys: num("maxKeys"), MaxNodes: num("maxNodes"), RatePerMin: num("ratePerMin"), DailyQuota: num("dailyQuota"),
				MonthlyBytes: int64(num("monthlyMiB")) << 20, MaxInFlight: num("maxInFlight")}
			_, err = s.setAccountLimits(ip, uid, l)
		case "delete":
			_, _, err = s.deleteAccount(ip, uid, strings.TrimSpace(r.PostFormValue("confirm")))
		default:
			http.NotFound(w, r)
			return
		}
		if errors.Is(err, store.ErrNoUser) {
			http.NotFound(w, r)
			return
		}
		if err != nil {
			data["Error"] = err.Error()
			break
		}
		back()
		return
	case path != "/admin/accounts" || post:
		http.NotFound(w, r)
		return
	}
	users, _, err := st.AccountsPage(maxAccountsPage, 0)
	invites, err2 := st.Invites()
	events, err3 := st.AccountEvents(0, 100)
	if err = errors.Join(err, err2, err3); err != nil && data["InviteLink"] == nil { // a new link is shown only here
		d.unreadable(w, data, err)
		return
	} else if err != nil {
		data["Error"] = "The lists on this page could not be read just now."
	} else if data["Error"] != nil {
		w.WriteHeader(http.StatusBadRequest)
	}
	data["Title"], data["Users"], data["Invites"], data["Events"] = "Accounts", users, invites, events
	data["Policy"], data["MaxAccounts"] = s.accountPolicy()
	data["Available"], data["Reason"] = s.acct.available(), s.acct.rpErr
	data["Now"] = time.Now()
	d.render(w, "accounts", data)
}
