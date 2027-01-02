// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"fmt"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/store"
)

// account makes an owner with the account limits l.
func account(t *testing.T, st *store.Store, l store.Limits) int64 {
	t.Helper()
	o, err := st.CreateOwner("alice")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetAccountLimits(o.ID, l); err != nil {
		t.Fatal(err)
	}
	return o.ID
}

func newPrincipal(t *testing.T, st *store.Store, a *Authenticator, nk store.NewKey) *Principal {
	t.Helper()
	_, secret, err := st.CreateKey("pepper", nk)
	if err != nil {
		t.Fatal(err)
	}
	p := a.Authenticate(secret)
	if p == nil {
		t.Fatal("new key refused")
	}
	return p
}

// Uses through direct tickets count against the account's own limits: reserved while the ticket is out, a request
// once reported, whichever of the account's keys asked.
func TestDirectUsesCountForTheAccount(t *testing.T) {
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name      string
		limits    store.Limits
		code, cap string
	}{
		{"day", store.Limits{DailyQuota: 10}, "quota_exceeded", CapDailyQuota},
		{"minute", store.Limits{RatePerMin: 10}, "rate_limited", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			st, a := setup(t)
			a.SetClock(func() time.Time { return now })
			owner := account(t, st, c.limits)
			keys := make([]*Principal, 3)
			for i := range keys {
				keys[i] = newPrincipal(t, st, a, store.NewKey{Name: fmt.Sprint("alice.", i), Owner: owner, RatePerMin: 1000})
			}
			exp, uses := now.Add(time.Minute), 0
			for i := range 20 { // each key in turn takes a ticket and uses it up
				p, jti := keys[i%3], fmt.Sprint("t", i)
				for range a.ReserveUses(p, 100, []string{jti}, exp) {
					a.UseReported(p, jti, now)
					uses++
				}
			}
			if uses != 10 {
				t.Fatalf("%d direct uses with an account limit of 10", uses)
			}
			if d := a.Admit(keys[2]); d == nil || d.Code.Name != c.code || d.Scope != ScopeAccount || d.Cap != c.cap {
				t.Fatalf("relayed request after the last use: %+v", d)
			}
		})
	}
}

// The uses one key's tickets hold are taken off what the account's other keys may do until they are used, given back or
// expired.
func TestReservedUsesHoldTheAccount(t *testing.T) {
	st, a := setup(t)
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	a.SetClock(func() time.Time { return now })
	owner := account(t, st, store.Limits{DailyQuota: 10})
	p := newPrincipal(t, st, a, store.NewKey{Name: "alice.a", Owner: owner})
	q := newPrincipal(t, st, a, store.NewKey{Name: "alice.b", Owner: owner})
	left := func(what string, want int) {
		t.Helper()
		if h := a.Headroom(q, 100); h != want {
			t.Fatalf("%s: the other key has %d requests left, want %d", what, h, want)
		}
	}
	if n := a.ReserveUses(p, 100, []string{"j"}, now.Add(time.Minute)); n != 5 { // half of 10
		t.Fatalf("ticket good for %d uses", n)
	}
	left("ticket issued", 5)
	a.Release(p, "j") // reported without a valid receipt: not counted
	left("one use given back", 6)
	a.UseReported(p, "j", now)
	left("one use reported", 6)
	a.SetUses(p, "j", 0)
	left("ticket withdrawn", 9)

	if n := a.ReserveUses(p, 100, []string{"k1", "k2"}, now.Add(90*time.Second)); n != 2 {
		t.Fatalf("uses per ticket %d", n)
	}
	for range 5 {
		if d := a.Admit(q); d != nil {
			t.Fatalf("refused with uses left: %+v", d)
		}
	}
	if d := a.Admit(q); d == nil || d.Code.Name != "rate_limited" || d.Cap != "" || d.Scope != ScopeAccount || d.RetryAfter != 90 {
		t.Fatalf("request while the rest is reserved: %+v", d)
	}
	now = now.Add(61 * time.Second)
	if w := a.RetryAfter(q); w != 29*time.Second {
		t.Fatalf("retry after %v, want the expiry of the other key's tickets", w)
	}
	now = now.Add(30 * time.Second)
	left("tickets expired", 4)
	for range 4 {
		if d := a.Admit(q); d != nil {
			t.Fatalf("refused with requests left: %+v", d)
		}
	}
	if d := a.Admit(p); d == nil || d.Code.Name != "quota_exceeded" || d.Cap != CapDailyQuota || d.Scope != ScopeAccount || d.RetryAfter < 3600 {
		t.Fatalf("request after the last one of the day: %+v", d)
	}
}

// A key without a rate of its own hears when the account's window has room again, not a fixed minute.
func TestAccountRateSaysWhenToComeBack(t *testing.T) {
	st, a := setup(t)
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	a.SetClock(func() time.Time { return now })
	p := newPrincipal(t, st, a, store.NewKey{Name: "alice.a", Owner: account(t, st, store.Limits{RatePerMin: 2})})
	for range 2 {
		if d := a.Admit(p); d != nil {
			t.Fatalf("refused: %+v", d)
		}
		now = now.Add(10 * time.Second)
	}
	if d := a.Admit(p); d == nil || d.Scope != ScopeAccount || d.RetryAfter != 40 {
		t.Fatalf("third request in the minute: %+v", d)
	}
}

// The same for a quota of the key's own: reserved uses hold requests back, only requests made use it up.
func TestReservedUsesDoNotUseUpTheKeysQuota(t *testing.T) {
	st, a := setup(t)
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	a.SetClock(func() time.Time { return now })
	p := newPrincipal(t, st, a, store.NewKey{Name: "a", DailyQuota: 2})
	if n := a.ReserveUses(p, 100, []string{"j"}, now.Add(90*time.Second)); n != 1 {
		t.Fatalf("ticket good for %d uses", n)
	}
	if d := a.Admit(p); d != nil {
		t.Fatalf("refused with a request left: %+v", d)
	}
	now = now.Add(20 * time.Second)
	if d := a.Admit(p); d == nil || d.Code.Name != "rate_limited" || d.Cap != "" || d.Scope != ScopeKey || d.RetryAfter != 70 {
		t.Fatalf("request while the last one is reserved: %+v", d)
	}
	a.UseReported(p, "j", now)
	if d := a.Admit(p); d == nil || d.Code.Name != "quota_exceeded" || d.Cap != CapDailyQuota || d.RetryAfter < 3600 {
		t.Fatalf("request after the last one was used: %+v", d)
	}
}
