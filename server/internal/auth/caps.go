// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"strconv"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/store"
)

// Per-account caps (docs/ACCOUNTS.md, "Limits"): the bytes the hub relays for an account's client keys in a UTC
// calendar month, and the account's requests in flight. Both count all of the account's client keys together.
//
// Timing: the bytes cap is checked when a request is admitted against the bytes of the requests that finished
// (AddBytes, called when the response is written), so requests already running when the cap is reached finish,
// and the cap can be overshot by what they carry (at most the in-flight requests' bodies). The in-flight cap is
// exact: Enter counts the request before it runs and its release after it ends, under one lock.

// Caps that emit quota.reached.
const (
	CapDailyQuota   = "dailyQuota"
	CapMonthlyBytes = "monthlyBytes"
	CapMaxInFlight  = "maxInFlight"
)

type monthCount struct {
	month string
	n     int64
}

// Month is the UTC calendar month of t (YYYY-MM).
func Month(t time.Time) string { return t.UTC().Format("2006-01") }

// NextMonth is 00:00 UTC on the first day of the month after t.
func NextMonth(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, 1, 0)
}

// accountMonthLocked is the account's relayed bytes this month, read once per month from the store (so the count
// survives restarts) and then kept in memory. Lock held.
func (a *Authenticator) accountMonthLocked(owner int64, now time.Time) *monthCount {
	m := Month(now)
	mc := a.bytes[owner]
	if mc == nil || mc.month != m {
		n, _ := a.st.OwnerClientBytesSince(owner, m+"-01")
		mc = &monthCount{month: m, n: n}
		if len(a.bytes) > 100000 {
			a.bytes = map[int64]*monthCount{}
		}
		a.bytes[owner] = mc
	}
	return mc
}

func (a *Authenticator) monthlyBytesDenialLocked(p *Principal, now time.Time) *Denial {
	if p.AccountMonthlyBytes <= 0 {
		return nil
	}
	if a.accountMonthLocked(p.Owner, now).n < p.AccountMonthlyBytes {
		return nil
	}
	return &Denial{Code: apierr.QuotaExceeded, Message: "the account's monthly cap of " + strconv.FormatInt(p.AccountMonthlyBytes, 10) +
		" relayed bytes is used up; resets on the 1st at 00:00 UTC", RetryAfter: int(NextMonth(now).Sub(now).Seconds()) + 1,
		Scope: ScopeAccount, Cap: CapMonthlyBytes}
}

// AddBytes counts n relayed bytes (request plus response body) of one of p's finished requests against its
// account's monthly cap.
func (a *Authenticator) AddBytes(p *Principal, n int64) {
	if p == nil || p.AccountMonthlyBytes <= 0 || n <= 0 {
		return
	}
	now := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.accountMonthLocked(p.Owner, now).n += n
}

// MonthlyBytes is the account's relayed bytes this month as the cap counts them (dashboards, tests).
func (a *Authenticator) MonthlyBytes(owner int64) int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.accountMonthLocked(owner, a.now()).n
}

func (a *Authenticator) busyDenialLocked(p *Principal) *Denial {
	if p.AccountMaxInFlight <= 0 || a.busy[p.Owner] < p.AccountMaxInFlight {
		return nil
	}
	return &Denial{Code: apierr.Busy, Message: "the account already has " + itoa(p.AccountMaxInFlight) +
		" requests in flight (its cap); retry when one has finished", RetryAfter: 1, Scope: ScopeAccount, Cap: CapMaxInFlight}
}

// Enter counts one request of p as in flight against its account's cap. It returns the function that ends it
// (call it once, when the request is done), or a Denial when the account already has its cap of requests
// running; a refused request does not count for the day. Accounts without the cap, the admin key and node keys always enter.
func (a *Authenticator) Enter(p *Principal) (func(), *Denial) {
	if p == nil || p.Kind == KindAdmin || p.Kind == KindOperator || p.AccountMaxInFlight <= 0 {
		return func() {}, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if d := a.busyDenialLocked(p); d != nil { // others entered after Admit, which counted this one already
		now := a.now()
		a.countDayLocked(p.Name, now, -1)
		if p.Kind == store.KindClient {
			a.countDayLocked(p.accountBucket(), now, -1)
		}
		a.st.RecordRefused(p.Name, p.Owner, now)
		return func() {}, d
	}
	a.busy[p.Owner]++
	owner, done := p.Owner, false
	return func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if done {
			return
		}
		done = true
		if a.busy[owner]--; a.busy[owner] <= 0 {
			delete(a.busy, owner)
		}
	}, nil
}

// InFlight is the number of requests the account has running (tests, dashboards).
func (a *Authenticator) InFlight(owner int64) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.busy[owner]
}
