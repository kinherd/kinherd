// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/store"
)

func setup(t *testing.T) (*store.Store, *Authenticator) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "a.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st, New(st, "pepper", "admin-key-0123456789abcdef0123456789", 60)
}

func TestBearer(t *testing.T) {
	for in, want := range map[string]string{"Bearer abc": "abc", "bearer  abc ": "abc", "Basic abc": "", "": "", "Bearer": ""} {
		if got := Bearer(in); got != want {
			t.Errorf("Bearer(%q)=%q want %q", in, got, want)
		}
	}
}

func TestAuthenticateAndScopes(t *testing.T) {
	st, a := setup(t)
	if p := a.Authenticate("admin-key-0123456789abcdef0123456789"); p == nil || p.Kind != KindAdmin || !p.Allows("anything") {
		t.Fatalf("admin: %+v", p)
	}
	if a.Authenticate("admin-key-0123456789abcdef012345678X") != nil || a.Authenticate("") != nil {
		t.Fatal("wrong admin key accepted")
	}
	k, secret, _ := st.CreateKey("pepper", store.NewKey{Name: "ha", Scopes: []string{"clip-*", "mobilenet-v2-int8"}})
	p := a.Authenticate(secret)
	if p == nil || p.Name != "ha" || p.RatePerMin != 60 {
		t.Fatalf("client: %+v", p)
	}
	for id, want := range map[string]bool{"clip-l14-336": true, "mobilenet-v2-int8": true, "mobilenet-v2-fp32": false, "yolo": false} {
		if p.Allows(id) != want {
			t.Errorf("Allows(%s) != %v", id, want)
		}
	}
	_ = st.RevokeKey(k.ID)
	a.Invalidate() // lookups are cached for a few seconds; a revoke invalidates them

	if a.Authenticate(secret) != nil {
		t.Fatal("revoked key accepted after Invalidate")
	}
}

func TestRateLimitAndQuota(t *testing.T) {
	st, a := setup(t)
	now := time.Date(2026, 11, 18, 23, 59, 0, 0, time.UTC)
	a.SetClock(func() time.Time { return now })
	_, secret, _ := st.CreateKey("pepper", store.NewKey{Name: "cam", RatePerMin: 3, DailyQuota: 5})
	p := a.Authenticate(secret)
	for i := 0; i < 3; i++ {
		if d := a.Admit(p); d != nil {
			t.Fatalf("request %d denied: %+v", i, d)
		}
	}
	d := a.Admit(p)
	if d == nil || d.Code.Name != "rate_limited" || d.RetryAfter != 60 {
		t.Fatalf("want rate_limited, got %+v", d)
	}
	now = now.Add(30 * time.Second)
	if d := a.Admit(p); d == nil || d.RetryAfter != 30 {
		t.Fatalf("still limited with 30 s left: %+v", d)
	}
	now = now.Add(31 * time.Second) // window moved; also a new UTC day → quota reset
	for i := 0; i < 3; i++ {
		if d := a.Admit(p); d != nil {
			t.Fatalf("after window: %+v", d)
		}
	}
	now = now.Add(61 * time.Second)
	_ = a.Admit(p)
	_ = a.Admit(p)
	if d := a.Admit(p); d == nil || d.Code.Name != "quota_exceeded" {
		t.Fatalf("want quota_exceeded, got %+v", d)
	}
	// quota persists across restarts via the usage table
	for i := 0; i < 4; i++ {
		st.Record(store.Entry{Time: now, Key: "q", IP: "x", Method: "GET", Endpoint: "/", Status: 200})
	}
	st.Flush()
	_, s2, _ := st.CreateKey("pepper", store.NewKey{Name: "q", DailyQuota: 5})
	a2 := New(st, "pepper", "", 60)
	a2.SetClock(func() time.Time { return now })
	q := a2.Authenticate(s2)
	if a2.Admit(q) != nil || a2.Admit(q) == nil {
		t.Fatal("quota not restored from usage")
	}
	if a.Admit(&Principal{Kind: KindAdmin}) != nil {
		t.Fatal("admin limited")
	}
}

func TestChargeCapsAtRateAndQuota(t *testing.T) {
	a := New(nil, "", "", 0)
	now := time.Unix(1_800_000_000, 0)
	a.SetClock(func() time.Time { return now })
	p := &Principal{Name: "k", Kind: "client", RatePerMin: 3}
	if a.Admit(p) != nil || a.Charge(p, 5) != 2 || a.Charge(p, 1) != 0 || a.Admit(p) == nil {
		t.Fatal("rate cap")
	}
	now = now.Add(time.Minute)
	if a.Charge(p, 2) != 2 {
		t.Fatal("window not reset")
	}
	if a.Charge(&Principal{Kind: KindAdmin}, 4) != 4 {
		t.Fatal("admin")
	}
}

func TestHeadroomAndConsume(t *testing.T) {
	st, a := setup(t)
	_, secret, _ := st.CreateKey("pepper", store.NewKey{Name: "q", RatePerMin: 10, DailyQuota: 6, Owner: store.HomeOwner})
	p := a.Authenticate(secret)
	if p.Owner != store.HomeOwner || p.Routing != store.RoutingBalanced || p.MaxPrice != nil {
		t.Fatalf("marketplace fields %+v", p)
	}
	if h := a.Headroom(p, 100); h != 6 {
		t.Fatalf("headroom %d", h)
	}
	if a.Admit(p) != nil {
		t.Fatal("admit")
	}
	a.Consume(p, 3) // reported direct uses
	if h := a.Headroom(p, 100); h != 2 {
		t.Fatalf("headroom after use %d", h)
	}
	if h := a.Headroom(p, 1); h != 1 {
		t.Fatalf("capped %d", h)
	}
	a.Consume(p, 5) // uses beyond the limit are still counted
	if h := a.Headroom(p, 100); h != 0 || a.Admit(p) == nil {
		t.Fatalf("over quota: headroom %d", h)
	}
	if h := a.Headroom(a.Authenticate("admin-key-0123456789abcdef0123456789"), 7); h != 7 {
		t.Fatalf("admin headroom %d", h)
	}
	if q := a.PrincipalOf(p.KeyID); q == nil || q.Name != "q" || q.RatePerMin != 10 {
		t.Fatalf("PrincipalOf %+v", q)
	}
}

// Uses reserved for issued tickets count against the headroom until reported or expired, also concurrently.
func TestReserveUses(t *testing.T) {
	st, a := setup(t)
	_, secret, _ := st.CreateKey("pepper", store.NewKey{Name: "r", RatePerMin: 1000, DailyQuota: 50})
	p := a.Authenticate(secret)
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC) // midday: the test steps the clock and must not cross a quota day
	a.SetClock(func() time.Time { return now })
	exp := now.Add(90 * time.Second)
	// A route call reserves at most half of the headroom (50): 12 each for two tickets, then half of the rest.
	if n := a.ReserveUses(p, 100, []string{"j1", "j2"}, exp); n != 12 {
		t.Fatalf("split %d", n)
	}
	if h := a.Headroom(p, 100); h != 26 {
		t.Fatalf("headroom %d", h)
	}
	for i, want := range []int{13, 6, 3, 2, 1, 1} {
		if n := a.ReserveUses(p, 100, []string{fmt.Sprint("h", i)}, exp); n != want {
			t.Fatalf("halving %d: %d, want %d", i, n, want)
		}
	}
	if h := a.Headroom(p, 100); h != 0 {
		t.Fatalf("headroom %d", h)
	}
	if n := a.ReserveUses(p, 100, []string{"none"}, exp); n != 0 {
		t.Fatalf("reserved beyond the headroom: %d", n)
	}
	if a.Admit(p) == nil {
		t.Fatal("admitted over reserved uses")
	}
	if d := a.RetryAfter(p); d != 90*time.Second { // the refused call took no rate slot: the next free use is a ticket expiring
		t.Fatalf("retry after %s", d)
	}
	for i := range 6 {
		a.SetUses(p, fmt.Sprint("h", i), 0)
	}
	a.SetUses(p, "j2", 0) // not issued
	a.SetUses(p, "j1", 10)
	if h := a.Headroom(p, 100); h != 40 {
		t.Fatalf("after release %d", h)
	}
	a.UseReported(p, "j1") // reserved → consumed: headroom unchanged
	if h := a.Headroom(p, 100); h != 40 {
		t.Fatalf("after use %d", h)
	}
	a.Release(p, "j1") // reported without a valid receipt: released, not counted
	if h := a.Headroom(p, 100); h != 41 {
		t.Fatalf("after release of an unverified use %d", h)
	}
	now = now.Add(2 * time.Minute) // j1 expired with 8 unused
	if h := a.Headroom(p, 100); h != 49 {
		t.Fatalf("after expiry %d", h)
	}
	// Concurrent reservations never exceed the headroom.
	var wg sync.WaitGroup
	var mu sync.Mutex
	total := 0
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			n := a.ReserveUses(p, 10, []string{fmt.Sprint("c", i)}, now.Add(time.Minute))
			mu.Lock()
			total += n
			mu.Unlock()
		}(i)
	}
	wg.Wait()
	if total != 49 {
		t.Fatalf("reserved %d of 49", total)
	}
	// Keys without limits reserve nothing and get the limit.
	_, free, _ := st.CreateKey("pepper", store.NewKey{Name: "free"})
	fa := New(st, "pepper", "", 0)
	if n := fa.ReserveUses(fa.Authenticate(free), 7, []string{"x", "y"}, exp); n != 7 {
		t.Fatalf("unlimited %d", n)
	}
}

// A request the daily quota refuses must not take a per-minute rate slot: with rate 3/min and quota 1, two refused
// requests just before midnight used to leave the first request of the new UTC day rate_limited.
func TestQuotaDenialTakesNoRateSlot(t *testing.T) {
	st, a := setup(t)
	now := time.Date(2026, 11, 18, 23, 59, 30, 0, time.UTC)
	a.SetClock(func() time.Time { return now })
	_, sec, err := st.CreateKey("pepper", store.NewKey{Name: "q", Scopes: []string{"*"}, RatePerMin: 3, DailyQuota: 1})
	if err != nil {
		t.Fatal(err)
	}
	p := a.Authenticate(sec)
	if d := a.Admit(p); d != nil {
		t.Fatalf("first: %+v", d)
	}
	for i := 0; i < 2; i++ {
		if d := a.Admit(p); d == nil || d.Code.Name != "quota_exceeded" {
			t.Fatalf("expected quota denial, got %+v", d)
		}
	}
	now = time.Date(2026, 11, 19, 0, 0, 10, 0, time.UTC) // new day: quota resets, still inside the rate window
	if d := a.Admit(p); d != nil {
		t.Fatalf("first request of the new day refused: %s (%s)", d.Code.Name, d.Message)
	}
}

// A rate-limited request takes no quota, and reserved ticket uses still count against both limits.
func TestRateDenialTakesNoQuotaAndReservationsStillCount(t *testing.T) {
	st, a := setup(t)
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	a.SetClock(func() time.Time { return now })
	_, sec, err := st.CreateKey("pepper", store.NewKey{Name: "r", Scopes: []string{"*"}, RatePerMin: 3, DailyQuota: 4})
	if err != nil {
		t.Fatal(err)
	}
	p := a.Authenticate(sec)
	for i := 0; i < 3; i++ {
		if d := a.Admit(p); d != nil {
			t.Fatalf("admit %d: %+v", i, d)
		}
	}
	for i := 0; i < 3; i++ {
		if d := a.Admit(p); d == nil || d.Code.Name != "rate_limited" {
			t.Fatalf("expected rate denial, got %+v", d)
		}
	}
	now = now.Add(time.Minute)
	// 3 of 4 quota used (the 3 rate-limited requests took none): one request left, but a reserved ticket use
	// holds it.
	if n := a.ReserveUses(p, 1, []string{"j"}, now.Add(time.Hour)); n != 1 {
		t.Fatalf("reserved %d", n)
	}
	if d := a.Admit(p); d == nil || d.Code.Name != "quota_exceeded" {
		t.Fatalf("reserved use must count against the quota: %+v", d)
	}
}
