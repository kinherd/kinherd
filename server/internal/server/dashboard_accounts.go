// SPDX-License-Identifier: Apache-2.0

package server

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/store"
)

// formInt reads a whole number of at least min from the form; label names the field in the refusal.
func formInt(r *http.Request, name, label string, min int) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(r.PostFormValue(name)))
	if err != nil || n < min {
		return 0, fmt.Errorf("%s: enter a whole number, %d or more", label, min)
	}
	return n, nil
}

// mib is n bytes in MiB, rounded up so that a small cap does not show as 0, which means no cap.
func mib(n int64) int64 { return (n + 1<<20 - 1) >> 20 }

// limitsForm reads the limits form of account uid. Every field must be a number: an empty one is no "no cap". The
// monthly cap is stored in bytes and shown in MiB, so it stays as it is when the shown number comes back.
func (s *Server) limitsForm(r *http.Request, uid int64) (store.Limits, error) {
	u, err := s.st.User(uid)
	if err != nil {
		return store.Limits{}, err
	}
	l, ok := s.st.AccountLimits(u.Owner)
	if !ok {
		return store.Limits{}, errLimitsUnreadable
	}
	month := int(mib(l.MonthlyBytes))
	shown := month
	for _, f := range []struct {
		name, label string
		dst         *int
	}{{"maxKeys", "Client keys", &l.MaxKeys}, {"maxNodes", "Devices", &l.MaxNodes}, {"ratePerMin", "Requests per minute", &l.RatePerMin},
		{"dailyQuota", "Requests per day", &l.DailyQuota}, {"monthlyMiB", "MiB relayed per month", &month}, {"maxInFlight", "Requests in flight", &l.MaxInFlight}} {
		if *f.dst, err = formInt(r, f.name, f.label, 0); err != nil {
			return store.Limits{}, err
		}
	}
	if month > maxMonthlyBytes>>20 {
		return store.Limits{}, fmt.Errorf("MiB relayed per month: at most %d", maxMonthlyBytes>>20)
	}
	if month != shown {
		l.MonthlyBytes = int64(month) << 20
	}
	return l, nil
}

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
		max, err := formInt(r, "maxAccounts", "Most accounts", 1)
		if err == nil {
			err = s.setAccountPolicy(ip, r.PostFormValue("registration"), max)
		}
		if err != nil {
			data["Error"] = err.Error()
			break
		}
		back()
		return
	case path == "/admin/accounts/invites" && post:
		days, err := formInt(r, "days", "Valid for (days)", 1)
		uses, err2 := formInt(r, "uses", "Uses", 1)
		code := ""
		if err = errors.Join(err, err2); err == nil {
			_, code, err = s.createAccountInvite(ip, r.PostFormValue("note"), days, uses, "")
		}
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
			var l store.Limits
			if l, err = s.limitsForm(r, uid); err == nil {
				_, err = s.setAccountLimits(ip, uid, l)
			}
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
