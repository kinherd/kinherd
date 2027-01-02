// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/store"
)

// quotaHub is a hub's limits and usage table, without the HTTP between them.
type quotaHub struct {
	st  *store.Store
	a   *Authenticator
	now time.Time
}

// request is one request as the server handles it: refused or admitted, then recorded. It returns what ends it and the
// name of the error.
func (h *quotaHub) request(p *Principal) (func(), string) {
	status, code, done := 200, "", func() {}
	d := h.a.Admit(p)
	if d == nil {
		done, d = h.a.Enter(p)
	}
	if d != nil {
		status, code = d.Code.Status, d.Code.Name
	}
	h.record(p, status, "")
	return done, code
}

// use is one use of ticket jti made at t, as the server handles its report.
func (h *quotaHub) use(p *Principal, jti string, t time.Time) {
	h.a.UseReported(p, jti, t)
	h.recordAt(t, p, 200, store.SourceDirect)
}

func (h *quotaHub) record(p *Principal, status int, source string) {
	h.recordAt(h.now, p, status, source)
}

func (h *quotaHub) recordAt(t time.Time, p *Principal, status int, source string) {
	h.st.Record(store.Entry{Time: t, Key: p.Name, Owner: p.Owner, IP: "x", Method: "POST", Endpoint: "/v1/models/m/run", Status: status, Source: source})
}

// fresh is the authenticator of a hub that was just started on the same database.
func (h *quotaHub) fresh() *Authenticator {
	h.st.Flush()
	a := New(h.st, "pepper", "admin-key-0123456789abcdef0123456789", 60)
	a.SetClock(func() time.Time { return h.now })
	return a
}

// dayCounts is how many requests of today a counts for the key and for its account.
func dayCounts(a *Authenticator, p *Principal, now time.Time) [2]int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return [2]int64{a.dayLocked(p.Name, now).n, a.accountDayLocked(p, now).n}
}

// Somebody keeps asking at the limit and then gets a larger one: a hub that was restarted lets them in like the one
// that kept running.
func TestRefusedRequestsDoNotUseUpTheDayAfterARestart(t *testing.T) {
	for _, c := range []struct {
		name    string
		key     int
		account store.Limits
		code    string
		raise   func(p *Principal)
	}{
		{"key", 10, store.Limits{}, "quota_exceeded", func(p *Principal) { p.DailyQuota = 40 }},
		{"account", 0, store.Limits{DailyQuota: 10}, "quota_exceeded", func(p *Principal) { p.AccountDailyQuota = 40 }},
		{"per minute", 40, store.Limits{RatePerMin: 10}, "rate_limited", func(p *Principal) { p.AccountRatePerMin = 0 }},
	} {
		t.Run(c.name, func(t *testing.T) {
			st, a := setup(t)
			h := &quotaHub{st: st, a: a, now: time.Date(2026, 11, 18, 21, 9, 0, 0, time.UTC)}
			a.SetClock(func() time.Time { return h.now })
			p := newPrincipal(t, st, a, store.NewKey{Name: "alice.a", Owner: account(t, st, c.account), DailyQuota: c.key, RatePerMin: 1000})
			for i := range 50 {
				if _, code := h.request(p); i < 10 && code != "" || i >= 10 && code != c.code {
					t.Fatalf("request %d: %q", i, code)
				}
			}
			q := *p
			c.raise(&q)
			for name, a := range map[string]*Authenticator{"running": a, "restarted": h.fresh()} {
				if d := a.Admit(&q); d != nil {
					t.Errorf("the %s hub refuses after 10 requests with room for 40: %+v", name, d)
				}
			}
			st.Flush()
			if u, err := st.UsageOf("2000-01-01", store.AllOwners); err != nil || len(u) != 1 || u[0].Requests != 50 || u[0].Errors != 40 {
				t.Errorf("the usage people see: %+v %v", u, err)
			}
		})
	}
}

// A request refused because too many others run takes nothing from the day.
func TestBusyTakesNothingFromTheDay(t *testing.T) {
	st, a := setup(t)
	h := &quotaHub{st: st, a: a, now: time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)}
	a.SetClock(func() time.Time { return h.now })
	p := newPrincipal(t, st, a, store.NewKey{Name: "alice.a", DailyQuota: 2, Owner: account(t, st, store.Limits{DailyQuota: 2, MaxInFlight: 1})})
	done, code := h.request(p)
	if code != "" {
		t.Fatal(code)
	}
	d := a.Admit(p)
	if d == nil || d.Code.Name != "busy" || d.Cap != CapMaxInFlight || d.Scope != ScopeAccount || d.RetryAfter != 1 {
		t.Fatalf("second request at once: %+v", d)
	}
	h.record(p, 429, "")
	done()
	// Two are let in by Admit before either enters: the second is refused by Enter, after the count.
	q := *p
	q.DailyQuota, q.AccountDailyQuota = 10, 10
	if d1, d2 := a.Admit(&q), a.Admit(&q); d1 != nil || d2 != nil {
		t.Fatalf("both at once: %+v, %+v", d1, d2)
	}
	done, _ = a.Enter(&q)
	h.record(p, 200, "")
	if _, d2 := a.Enter(&q); d2 == nil || *d2 != *d {
		t.Fatalf("Admit and Enter differ: %+v, %+v", d, d2)
	}
	h.record(p, 429, "")
	done()
	for name, a := range map[string]*Authenticator{"running": a, "restarted": h.fresh()} {
		if n := dayCounts(a, p, h.now); n != [2]int64{2, 2} {
			t.Errorf("%s hub: %v requests today, want 2", name, n)
		}
	}
}

// Over random histories a hub that was just started counts the same requests of today as the one that kept running:
// requests answered and refused by every limit, direct uses reported at once or after midnight, limits that change or go away and come back, a restart in
// between, and midnight.
func TestQuotaAfterRestartMatchesRunningHub(t *testing.T) {
	refused := map[string]int{}
	st, _ := setup(t)
	for seed := uint64(1); seed <= 320; seed++ {
		r := rand.New(rand.NewPCG(seed, 21))
		h := &quotaHub{st: st, now: time.Date(2026, 12, 5, 23, 30, 0, 0, time.UTC)}
		h.a = h.fresh()
		some := func(n int) int { // a limit, or none
			return max(r.IntN(n+n/2)-n/2, 0)
		}
		o, err := st.CreateOwner(fmt.Sprint("alice", seed))
		if err != nil {
			t.Fatal(err)
		}
		keys := make([]*Principal, 3)
		for i := range keys {
			keys[i] = newPrincipal(t, st, h.a, store.NewKey{Name: fmt.Sprint("alice", seed, ".", i), Owner: o.ID})
		}
		limits := func() {
			day, rate, busy := some(40), some(12), some(4)
			for _, p := range keys {
				p.DailyQuota, p.RatePerMin, p.TPMLimit = some(20), some(8), some(100)
				p.AccountDailyQuota, p.AccountRatePerMin, p.AccountMaxInFlight = day, rate, busy
			}
		}
		limits()
		var running []func()
		for step := range 120 {
			h.now = h.now.Add(time.Duration(r.IntN(30)) * time.Second)
			p := keys[r.IntN(len(keys))]
			if r.IntN(10) == 0 { // else the store writes its queue when it likes
				st.Flush()
			}
			switch n := r.IntN(20); {
			case n < 13:
				done, code := h.request(p)
				refused[code]++
				running = append(running, done)
			case n < 15 && len(running) > 0:
				running[0]()
				running = running[1:]
			case n < 17: // a ticket, some of its uses reported
				jti := fmt.Sprint(seed, ".", step)
				for range min(h.a.ReserveUses(p, 3, []string{jti}, h.now.Add(time.Minute)), r.IntN(4)) {
					h.use(p, jti, h.now.Add(-time.Duration(r.IntN(120))*time.Second))
				}
			case n == 17:
				h.a.RecordTokens(p, int64(r.IntN(60)))
			case n == 18:
				limits()
			case r.IntN(4) == 0:
				h.a, running = h.fresh(), nil
			}
			if step%10 != 9 {
				continue
			}
			f := h.fresh()
			for _, p := range keys {
				if got, want := dayCounts(f, p, h.now), dayCounts(h.a, p, h.now); got != want {
					t.Fatalf("seed %d step %d: %s and its account made %v requests today after a restart, %v in the running hub", seed, step, p.Name, got, want)
				}
			}
		}
	}
	for _, code := range []string{"", "quota_exceeded", "rate_limited", "token_rate_limited", "busy"} {
		if refused[code] < 50 {
			t.Errorf("only %d requests ended with %q: the histories do not cover it", refused[code], code)
		}
	}
}

// Direct uses are the first a new day, or a hub that was just started, hears of a key. They are in the day once, whether
// the store has written them when the first request comes, still queues them, or writes them between two.
func TestDirectUsesBeforeTheFirstRequestOfTheDay(t *testing.T) {
	for _, c := range []struct {
		name         string
		key, account int
		later        bool // the quota is set after the uses
	}{
		{"key", 100, 0, false},
		{"account", 0, 100, false},
		{"both", 100, 100, false},
		{"key, set later", 100, 0, true},
		{"account, set later", 0, 100, true},
	} {
		for _, written := range []string{"never", "before the uses are counted", "after each use", "before the first request"} {
			t.Run(c.name+", written "+written, func(t *testing.T) {
				st, a := setup(t)
				h := &quotaHub{st: st, now: time.Date(2026, 11, 18, 0, 0, 1, 0, time.UTC)}
				owner := account(t, st, store.Limits{})
				p := newPrincipal(t, st, a, store.NewKey{Name: "alice.a", Owner: owner, RatePerMin: 1000})
				other := newPrincipal(t, st, a, store.NewKey{Name: "alice.b", Owner: owner, RatePerMin: 1000})
				h.a = h.fresh()
				if written == "before the uses are counted" {
					h.a.SetClock(func() time.Time { st.Flush(); return h.now })
				}
				limit := func() { p.DailyQuota, p.AccountDailyQuota, other.AccountDailyQuota = c.key, c.account, c.account }
				if !c.later {
					limit()
				}
				for i := range 50 {
					h.use(p, fmt.Sprint(i), h.now)
					if written == "after each use" {
						st.Flush()
					}
				}
				// made yesterday, reported today: in the day before, here as in the store
				h.use(p, "late", h.now.Add(-2*time.Second))
				limit()
				if written == "before the first request" {
					st.Flush()
				}
				asks := p
				if c.key == 0 { // the account's other key has what the first one left
					asks = other
				}
				in := 0
				for range 100 {
					if _, code := h.request(asks); code == "" {
						in++
					}
				}
				if in != 50 {
					t.Errorf("%d requests let in after 50 uses, with a quota of 100", in)
				}
				if got, want := dayCounts(h.a, p, h.now), dayCounts(h.fresh(), p, h.now); got != want {
					t.Errorf("%v requests today, %v after a restart", got, want)
				}
			})
		}
	}
}
