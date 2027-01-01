// SPDX-License-Identifier: Apache-2.0

package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/credits"
)

const c1 = credits.Unit // one credit

type creditFix struct {
	t                      *testing.T
	s                      *Store
	buyer, seller, seller2 int64
	node, node2            int64 // the seller's node keys
	now                    time.Time
}

func newCreditFix(t *testing.T) *creditFix {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "hub.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	f := &creditFix{t: t, s: s, now: time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)}
	f.buyer = f.owner("buyer")
	f.seller = f.owner("seller")
	f.seller2 = f.owner("seller2")
	f.node = f.nodeKey("tv", f.seller)
	f.node2 = f.nodeKey("phone", f.seller)
	t.Cleanup(func() {
		if err := s.CreditCheck(); err != nil {
			t.Errorf("CreditCheck at the end: %v", err)
		}
	})
	return f
}

func (f *creditFix) owner(name string) int64 {
	o, err := f.s.CreateOwner(name)
	if err != nil {
		f.t.Fatal(err)
	}
	return o.ID
}

func (f *creditFix) nodeKey(name string, owner int64) int64 {
	k, _, err := f.s.CreateKey("pepper", NewKey{Name: name, Kind: KindNode, Owner: owner})
	if err != nil {
		f.t.Fatal(err)
	}
	return k.ID
}

func (f *creditFix) check() {
	f.t.Helper()
	if err := f.s.CreditCheck(); err != nil {
		f.t.Fatal(err)
	}
}

func (f *creditFix) grant(owner int64, amount credits.Micro) {
	f.t.Helper()
	if _, _, err := f.s.GrantCredits(CreditGrant{Owner: owner, Amount: amount, Ref: fmt.Sprintf("g-%d-%d", owner, time.Now().UnixNano()), Tag: "test", Actor: "test"}, f.now); err != nil {
		f.t.Fatal(err)
	}
}

func (f *creditFix) reserve(ref string, amount credits.Micro) Hold {
	f.t.Helper()
	h, err := f.s.Reserve(f.req(ref, amount))
	if err != nil {
		f.t.Fatal(err)
	}
	return h
}

func (f *creditFix) req(ref string, amount credits.Micro) HoldRequest {
	return HoldRequest{Ref: ref, Buyer: f.buyer, KeyName: "app", Model: "stub-embed", Source: HoldRelay, Amount: amount, FeeBps: 1500,
		ExpiresAt: time.Now().Add(time.Hour), Seller: f.seller, Node: "tv", NodeKey: f.node, SizeClass: credits.SizeS, PriceVersion: "v1"}
}

func (f *creditFix) settlement(price credits.Micro) CreditSettlement {
	return CreditSettlement{Seller: f.seller, NodeKey: f.node, Node: "tv", Price: price, SellerSince: f.now.AddDate(-1, 0, 0)}
}

func (f *creditFix) summary(owner int64) CreditSummary {
	f.t.Helper()
	sum, err := f.s.CreditSummary(owner, credits.EarnPolicy{}, f.now)
	if err != nil {
		f.t.Fatal(err)
	}
	return sum
}

func (f *creditFix) events(typ string) []Event {
	f.t.Helper()
	rows, err := f.s.EventsAfter(0, 10000, AllOwners)
	if err != nil {
		f.t.Fatal(err)
	}
	var out []Event
	for _, r := range rows {
		if r.Type != typ {
			continue
		}
		var e Event
		if err := json.Unmarshal(r.Body, &e); err != nil {
			f.t.Fatal(err)
		}
		if e.Owner != r.Owner || e.ID != r.ID {
			f.t.Fatalf("event row and body differ: %+v %s", r, r.Body)
		}
		out = append(out, e)
	}
	return out
}

func entrySum(es []CreditEntry) credits.Micro {
	var s credits.Micro
	for _, e := range es {
		s += e.Amount
	}
	return s
}

func TestCreditSettleSplitsAndSumsToZero(t *testing.T) {
	f := newCreditFix(t)
	f.grant(f.buyer, 10*c1)
	f.reserve("r:1:a", 4*c1)
	f.check()
	if s := f.summary(f.buyer); s.Available != 6*c1 || s.Held != 4*c1 {
		t.Fatalf("after reserve %+v", s)
	}
	res, err := f.s.SettleHold("r:1:a", f.settlement(4*c1), credits.EarnPolicy{}, f.now)
	if err != nil || !res.Settled {
		t.Fatalf("%+v %v", res, err)
	}
	// earn = floor(4 × 0.85) = 3.4 credits, fee 0.6
	if res.Price != 4*c1 || res.Earn != 3_400_000 || res.Fee != 600_000 || res.Pending != nil || len(res.Entries) != 3 || entrySum(res.Entries) != 0 {
		t.Fatalf("%+v", res)
	}
	if res.Hold.State != HoldCaptured || res.Hold.Captured != 4*c1 || res.Hold.NodeKey != f.node || res.Hold.Seller != f.seller {
		t.Fatalf("hold %+v", res.Hold)
	}
	f.check()
	if s := f.summary(f.buyer); s.Available != 6*c1 || s.Held != 0 {
		t.Fatalf("buyer %+v", s)
	}
	if s := f.summary(f.seller); s.Available != 3_400_000 || s.Pending != 0 || s.EarnedToday != 3_400_000 {
		t.Fatalf("seller %+v", s)
	}
	if p, _ := f.s.PlatformBalance(); p != 600_000 {
		t.Fatalf("platform %s", p)
	}
	// Idempotent per hold: a second settlement, or a release, changes nothing.
	if _, err := f.s.SettleHold("r:1:a", f.settlement(4*c1), credits.EarnPolicy{}, f.now); !errors.Is(err, ErrNotHeld) {
		t.Fatalf("second settle: %v", err)
	}
	if _, err := f.s.ReleaseHold("r:1:a", credits.ReleaseNotServed, f.now); !errors.Is(err, ErrNotHeld) {
		t.Fatalf("release after settle: %v", err)
	}
	ev := f.events(credits.EventSettled)
	if len(ev) != 1 || ev[0].Owner != f.buyer || ev[0].ID != DerivedEventID(credits.EventSettled, "r:1:a") || res.EventIDs[0] != ev[0].ID {
		t.Fatalf("events %+v", ev)
	}
	var d credits.SettledData
	if err := json.Unmarshal(ev[0].Data, &d); err != nil {
		t.Fatal(err)
	}
	var sum credits.Micro
	for _, e := range d.Entries {
		sum += e.Amount
	}
	if sum != 0 || len(d.Entries) != 3 || d.Price != 4*c1 || d.Earn != 3_400_000 || d.Fee != 600_000 || d.Seller != f.seller || d.Node != f.node ||
		d.SizeClass != credits.SizeS || d.PriceVersion != "v1" || d.Source != HoldRelay || d.PendingUntil != nil {
		t.Fatalf("settled data %+v", d)
	}
	if !strings.Contains(string(ev[0].Data), `"price":4`) || !strings.Contains(string(ev[0].Data), `"earn":3.4`) {
		t.Fatalf("amounts not exact decimals: %s", ev[0].Data)
	}
}

func TestCreditSplitRounding(t *testing.T) {
	for _, c := range []struct {
		price     credits.Micro
		bps       int64
		earn, fee credits.Micro
	}{{1, 1500, 0, 1}, {7, 1500, 5, 2}, {1_000_001, 1500, 850_000, 150_001}, {100 * c1, 1500, 85 * c1, 15 * c1}, {3, 0, 3, 0}, {3, 10000, 0, 3}} {
		e, fee := credits.Split(c.price, c.bps)
		if e != c.earn || fee != c.fee || e+fee != c.price {
			t.Fatalf("Split(%d, %d) = %d, %d", c.price, c.bps, e, fee)
		}
	}
	// A settlement where the earn rounds to 0 writes only spend and fee, still summing to 0.
	f := newCreditFix(t)
	f.grant(f.buyer, c1)
	f.reserve("r:tiny", 1)
	res, err := f.s.SettleHold("r:tiny", f.settlement(1), credits.EarnPolicy{Pending: time.Hour}, f.now)
	if err != nil || !res.Settled || len(res.Entries) != 2 || entrySum(res.Entries) != 0 || res.Pending != nil {
		t.Fatalf("%+v %v", res, err)
	}
	f.check()
}

func TestCreditSettleCapsPriceAtHold(t *testing.T) {
	f := newCreditFix(t)
	f.grant(f.buyer, 10*c1)
	f.reserve("r:cap", 2*c1)
	res, err := f.s.SettleHold("r:cap", f.settlement(5*c1), credits.EarnPolicy{}, f.now)
	if err != nil || res.Price != 2*c1 {
		t.Fatalf("%+v %v", res, err)
	}
	if s := f.summary(f.buyer); s.Available != 8*c1 {
		t.Fatalf("%+v", s)
	}
	f.check()
}

func TestCreditPendingAndMaturing(t *testing.T) {
	f := newCreditFix(t)
	f.grant(f.buyer, 10*c1)
	pol := credits.EarnPolicy{Pending: 72 * time.Hour, PendingYoung: 14 * 24 * time.Hour, YoungAge: 30 * 24 * time.Hour}
	f.reserve("r:old", c1)
	st := f.settlement(c1)
	res, err := f.s.SettleHold("r:old", st, pol, f.now)
	if err != nil || res.Pending == nil || !res.Pending.Equal(f.now.Add(72*time.Hour)) {
		t.Fatalf("%+v %v", res, err)
	}
	// A young seller account: 14 days.
	f.reserve("r:young", c1)
	st.SellerSince = f.now.AddDate(0, 0, -3)
	res2, err := f.s.SettleHold("r:young", st, pol, f.now)
	if err != nil || res2.Pending == nil || !res2.Pending.Equal(f.now.Add(14*24*time.Hour)) {
		t.Fatalf("%+v %v", res2, err)
	}
	f.check()
	s := f.summary(f.seller)
	if s.Available != 0 || s.Pending != 1_700_000 || s.NextAvailableAt == nil || !s.NextAvailableAt.Equal(f.now.Add(72*time.Hour)) {
		t.Fatalf("seller %+v", s)
	}
	// Pending earnings cannot be spent.
	if _, err := f.s.Reserve(HoldRequest{Ref: "r:s", Buyer: f.seller, KeyName: "x", Model: "m", Source: HoldRelay, Amount: 1, FeeBps: 1500,
		ExpiresAt: time.Now().Add(time.Hour), SizeClass: credits.SizeS}); !errors.Is(err, ErrInsufficient) {
		t.Fatalf("spent a pending earn: %v", err)
	}
	ev := f.events(credits.EventSettled)
	var d credits.SettledData
	_ = json.Unmarshal(ev[0].Data, &d)
	if d.PendingUntil == nil || !d.Entries[1].Pending || d.Entries[1].Kind != credits.KindEarn {
		t.Fatalf("settled data %+v", d)
	}
	es, _ := f.s.CreditEntries(f.seller, 0, 10)
	if len(es) != 2 || es[0].LotState != credits.LotPending || es[0].AvailableAt == nil || es[0].Node != "tv" || es[0].Counterparty != f.buyer {
		t.Fatalf("entries %+v", es)
	}
	if n, err := f.s.MaturePending(f.now.Add(71*time.Hour), 100); err != nil || n != 0 {
		t.Fatalf("matured early: %d %v", n, err)
	}
	if n, err := f.s.MaturePending(f.now.Add(72*time.Hour), 100); err != nil || n != 1 {
		t.Fatalf("mature: %d %v", n, err)
	}
	f.check()
	if n, _ := f.s.MaturePending(f.now.Add(72*time.Hour), 100); n != 0 {
		t.Fatal("matured twice")
	}
	s = f.summary(f.seller)
	if s.Available != 850_000 || s.Pending != 850_000 {
		t.Fatalf("seller after maturing %+v", s)
	}
	av := f.events(credits.EventAvailable)
	if len(av) != 1 || av[0].Owner != f.seller || av[0].ID != DerivedEventID(credits.EventAvailable, fmt.Sprint(res.Entries[1].ID)) {
		t.Fatalf("available %+v", av)
	}
	es, _ = f.s.CreditEntries(f.seller, 0, 10)
	if es[1].LotState != credits.LotAvailable || es[1].AvailableAt == nil || !es[1].AvailableAt.Equal(f.now.Add(72*time.Hour)) {
		t.Fatalf("matured entry %+v", es[1])
	}
	if n, _ := f.s.MaturePending(f.now.Add(15*24*time.Hour), 100); n != 1 {
		t.Fatal("young lot")
	}
	f.check()
}

func TestCreditReleaseReasons(t *testing.T) {
	f := newCreditFix(t)
	f.grant(f.buyer, 100*c1)
	pol := credits.EarnPolicy{MaxPerDay: 10 * c1, PairShare: 25} // pair cap 2.5 credits
	cases := []struct {
		name   string
		st     func() CreditSettlement
		reason string
	}{
		{"own", func() CreditSettlement { s := f.settlement(c1); s.Seller = f.buyer; return s }, credits.ReleaseOwn},
		{"no seller", func() CreditSettlement { s := f.settlement(c1); s.Seller = 0; return s }, credits.ReleaseOwn},
		{"same network", func() CreditSettlement { s := f.settlement(c1); s.SameNetwork = true; return s }, credits.ReleaseSameNetwork},
	}
	for i, c := range cases {
		ref := fmt.Sprintf("r:rel:%d", i)
		f.reserve(ref, c1)
		res, err := f.s.SettleHold(ref, c.st(), pol, f.now)
		if err != nil || res.Settled || res.Reason != c.reason || res.Hold.State != HoldRefunded || res.Price != 0 {
			t.Fatalf("%s: %+v %v", c.name, res, err)
		}
	}
	// Pair cap: 2 credits earn 1.7; a third would push the pair to 2.55 > 2.5.
	for i := 0; i < 3; i++ {
		ref := fmt.Sprintf("r:pair:%d", i)
		f.reserve(ref, c1)
		res, err := f.s.SettleHold(ref, f.settlement(c1), pol, f.now)
		if err != nil {
			t.Fatal(err)
		}
		if want := i < 2; res.Settled != want || (!want && res.Reason != credits.ReleaseEarnCap) {
			t.Fatalf("pair %d: %+v", i, res)
		}
	}
	if ok, why, _ := f.s.CanEarn(f.seller, f.buyer, f.node, c1, pol, f.now); ok || why != credits.ReleaseEarnCap {
		t.Fatalf("CanEarn at the pair cap: %v %s", ok, why)
	}
	// Another buyer may still pay the seller; the next UTC day the pair starts again.
	other := f.owner("other")
	if ok, _, _ := f.s.CanEarn(f.seller, other, f.node, c1, pol, f.now); !ok {
		t.Fatal("other buyer refused")
	}
	if ok, _, _ := f.s.CanEarn(f.seller, f.buyer, f.node, c1, pol, f.now.Add(24*time.Hour)); !ok {
		t.Fatal("next day refused")
	}
	// Daily cap: 10 credits per seller; one 12-credit request earns 10.2 > 10.
	f.reserve("r:day", 12*c1)
	pol2 := credits.EarnPolicy{MaxPerDay: 10 * c1}
	res, err := f.s.SettleHold("r:day", f.settlement(12*c1), pol2, f.now)
	if err != nil || res.Settled || res.Reason != credits.ReleaseEarnCap {
		t.Fatalf("daily cap: %+v %v", res, err)
	}
	// Frozen node: released.
	if _, _, err := f.s.FreezeCredits(CreditFreeze{Owner: f.seller, NodeKey: f.node, Ref: "fz1", Reason: "test", Actor: "op"}, f.now); err != nil {
		t.Fatal(err)
	}
	f.reserve("r:frozen", c1)
	res, err = f.s.SettleHold("r:frozen", f.settlement(c1), credits.EarnPolicy{}, f.now)
	if err != nil || res.Settled || res.Reason != credits.ReleaseFrozen {
		t.Fatalf("frozen: %+v %v", res, err)
	}
	// The seller's other node is not frozen.
	f.reserve("r:node2", c1)
	st := f.settlement(c1)
	st.NodeKey = f.node2
	if res, err := f.s.SettleHold("r:node2", st, credits.EarnPolicy{}, f.now); err != nil || !res.Settled {
		t.Fatalf("other node: %+v %v", res, err)
	}
	f.check()
	rel := f.events(credits.EventReleased)
	if len(rel) != 6 {
		t.Fatalf("%d released events", len(rel))
	}
	for _, e := range rel {
		var d credits.ReleasedData
		_ = json.Unmarshal(e.Data, &d)
		if e.Owner != f.buyer || d.Amount <= 0 || d.Reason == "" || e.ID != DerivedEventID(credits.EventReleased, d.Hold) {
			t.Fatalf("released %+v %+v", e, d)
		}
	}
	// Buyer paid exactly for the three settled requests (1 + 1 + 1 credits).
	if s := f.summary(f.buyer); s.Available != 97*c1 || s.Held != 0 {
		t.Fatalf("buyer %+v", s)
	}
}

func TestCreditHoldEndsInExactlyOneEvent(t *testing.T) {
	f := newCreditFix(t)
	f.grant(f.buyer, 10*c1)
	f.reserve("r:a", c1)
	f.reserve("r:b", c1)
	r := f.req("r:c", c1)
	r.ExpiresAt = time.Now().Add(-time.Minute)
	if _, err := f.s.Reserve(r); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.ReleaseHold("r:a", credits.ReleaseNotServed, f.now); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Refund("r:b", "not served"); err != nil {
		t.Fatal(err)
	}
	if n, err := f.s.ExpireHolds(time.Now(), time.Time{}); err != nil || n != 1 {
		t.Fatalf("expire %d %v", n, err)
	}
	// The listing-priced capture paths refuse credit holds.
	f.reserve("r:d", c1)
	if _, err := f.s.Capture("r:d", Settlement{Seller: f.seller, Amount: c1}); err == nil {
		t.Fatal("Capture settled a credit hold")
	}
	if _, err := f.s.ReleaseHold("r:d", "", f.now); err != nil {
		t.Fatal(err)
	}
	rel := f.events(credits.EventReleased)
	reasons := map[string]string{}
	for _, e := range rel {
		var d credits.ReleasedData
		_ = json.Unmarshal(e.Data, &d)
		reasons[d.Hold] = d.Reason
	}
	if len(rel) != 4 || reasons["r:a"] != credits.ReleaseNotServed || reasons["r:b"] != credits.ReleaseNotServed || reasons["r:c"] != credits.ReleaseExpired ||
		reasons["r:d"] != credits.ReleaseNotServed {
		t.Fatalf("%v", reasons)
	}
	if s := f.summary(f.buyer); s.Available != 10*c1 {
		t.Fatalf("%+v", s)
	}
	f.check()
}

// No negative balance under concurrency: 40 requests race for a balance that covers 10.
func TestCreditConcurrentReservesNeverOverdraw(t *testing.T) {
	f := newCreditFix(t)
	f.grant(f.buyer, 10*c1)
	var ok, short atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := f.s.Reserve(f.req(fmt.Sprintf("r:race:%d", i), c1))
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, ErrInsufficient):
				short.Add(1)
			default:
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	if ok.Load() != 10 || short.Load() != 30 {
		t.Fatalf("ok %d, insufficient %d", ok.Load(), short.Load())
	}
	f.check()
	// Settling the same holds concurrently, each from two goroutines: each hold settles once.
	var settled atomic.Int32
	for i := 0; i < 40; i++ {
		for j := 0; j < 2; j++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				res, err := f.s.SettleHold(fmt.Sprintf("r:race:%d", i), f.settlement(c1), credits.EarnPolicy{Pending: time.Hour}, f.now)
				if err == nil && res.Settled {
					settled.Add(1)
				} else if err != nil && !errors.Is(err, ErrNotHeld) && !errors.Is(err, sql.ErrNoRows) {
					t.Error(err)
				}
			}(i)
		}
	}
	wg.Wait()
	if settled.Load() != 10 {
		t.Fatalf("settled %d", settled.Load())
	}
	if n := len(f.events(credits.EventSettled)); n != 10 {
		t.Fatalf("%d settled events", n)
	}
	if s := f.summary(f.buyer); s.Available != 0 || s.Held != 0 {
		t.Fatalf("%+v", s)
	}
	if s := f.summary(f.seller); s.Pending != 8_500_000 {
		t.Fatalf("%+v", s)
	}
	f.check()
}

func TestCreditGrants(t *testing.T) {
	f := newCreditFix(t)
	g := CreditGrant{Owner: f.buyer, Amount: 20 * c1, Ref: credits.WelcomeRef(f.buyer), Tag: credits.TagWelcome, Memo: "welcome grant", Actor: "policy"}
	e, dup, err := f.s.GrantCredits(g, f.now)
	if err != nil || dup || e.Amount != 20*c1 || e.Ref != "grant:welcome:"+fmt.Sprint(f.buyer) || e.Tag != credits.TagWelcome || e.ID == 0 {
		t.Fatalf("%+v %v %v", e, dup, err)
	}
	e2, dup, err := f.s.GrantCredits(g, f.now)
	if err != nil || !dup || e2.ID != e.ID {
		t.Fatalf("second: %+v %v %v", e2, dup, err)
	}
	if s := f.summary(f.buyer); s.Available != 20*c1 {
		t.Fatalf("%+v", s)
	}
	ev := f.events(credits.EventGranted)
	if len(ev) != 1 || ev[0].Owner != f.buyer || ev[0].ID != DerivedEventID(credits.EventGranted, "grant:"+g.Ref) ||
		!strings.Contains(string(ev[0].Data), `"expiresAt":null`) {
		t.Fatalf("%+v", ev)
	}
	// The operator's old grant route writes the same kind of entry, tagged operator, and stays idempotent.
	if err := f.s.Grant(f.seller, 3*c1, "op-1", "top-up"); err != nil {
		t.Fatal(err)
	}
	if err := f.s.Grant(f.seller, 3*c1, "op-1", "top-up"); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("second Grant: %v", err)
	}
	es, _ := f.s.CreditEntries(f.seller, 0, 5)
	if len(es) != 1 || es[0].Kind != credits.KindGrant || es[0].Tag != credits.TagOperator || es[0].Amount != 3*c1 {
		t.Fatalf("%+v", es)
	}
	for _, bad := range []CreditGrant{{Owner: f.buyer, Amount: 0, Ref: "x"}, {Owner: f.buyer, Amount: c1}, {Owner: f.buyer, Amount: -c1, Ref: "y"},
		{Owner: f.buyer, Amount: c1, Ref: strings.Repeat("r", 129)}} {
		if _, _, err := f.s.GrantCredits(bad, f.now); !errors.Is(err, ErrCreditInput) {
			t.Fatalf("%+v: %v", bad, err)
		}
	}
	if _, _, err := f.s.GrantCredits(CreditGrant{Owner: 999, Amount: c1, Ref: "z"}, f.now); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unknown owner: %v", err)
	}
	f.check()
}

func TestCreditAdjustments(t *testing.T) {
	f := newCreditFix(t)
	a := CreditAdjustment{Owner: f.buyer, Amount: 5 * c1, Ref: "adj-1", Reason: "goodwill", Actor: "console:op"}
	es, dup, err := f.s.AdjustCredits(a, f.now)
	if err != nil || dup || len(es) != 1 || es[0].Kind != credits.KindAdjustment || es[0].Ref != "adjust:adj-1:1" {
		t.Fatalf("%+v %v", es, err)
	}
	if _, dup, _ := f.s.AdjustCredits(a, f.now); !dup {
		t.Fatal("not idempotent")
	}
	if _, _, err := f.s.AdjustCredits(CreditAdjustment{Owner: f.buyer, Amount: -6 * c1, Ref: "adj-2", Reason: "x", Actor: "y"}, f.now); !errors.Is(err, ErrInsufficient) {
		t.Fatalf("overdraw: %v", err)
	}
	if _, _, err := f.s.AdjustCredits(CreditAdjustment{Owner: f.buyer, Amount: -2 * c1, Ref: "adj-3", Reason: "x", Actor: "y"}, f.now); err != nil {
		t.Fatal(err)
	}
	if s := f.summary(f.buyer); s.Available != 3*c1 {
		t.Fatalf("%+v", s)
	}
	for _, bad := range []CreditAdjustment{{Owner: f.buyer, Amount: c1, Ref: "b1", Actor: "y"}, {Owner: f.buyer, Amount: c1, Ref: "b2", Reason: "x"},
		{Owner: f.buyer, Amount: 0, Ref: "b3", Reason: "x", Actor: "y"}} {
		if _, _, err := f.s.AdjustCredits(bad, f.now); !errors.Is(err, ErrCreditInput) {
			t.Fatalf("%+v: %v", bad, err)
		}
	}
	ev := f.events(credits.EventAdjusted)
	if len(ev) != 2 || ev[0].ID != DerivedEventID(credits.EventAdjusted, "adj-1") {
		t.Fatalf("%+v", ev)
	}
	f.check()
}

func TestCreditReversal(t *testing.T) {
	f := newCreditFix(t)
	f.grant(f.buyer, 10*c1)
	pol := credits.EarnPolicy{Pending: 72 * time.Hour}
	f.reserve("r:bad", 2*c1)
	res, err := f.s.SettleHold("r:bad", f.settlement(2*c1), pol, f.now)
	if err != nil || !res.Settled {
		t.Fatal(err)
	}
	earn := res.Entries[1]
	rv := CreditReversal{Entry: earn.ID, Ref: "rev-1", Reason: "wrong answer", Actor: "console:op"}
	if _, _, err := f.s.AdjustCredits(CreditAdjustment{Owner: f.buyer, Amount: c1, Ref: "rev-1", Reason: "x", Actor: "y"}, f.now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.s.ReverseEarn(rv, f.now); !errors.Is(err, ErrRefConflict) {
		t.Fatalf("ref reused across kinds: %v", err)
	}
	rv.Ref = "rev-2"
	es, dup, err := f.s.ReverseEarn(rv, f.now)
	if err != nil || dup || len(es) != 3 || entrySum(es) != 0 {
		t.Fatalf("%+v %v", es, err)
	}
	if es[0].Owner != f.seller || es[0].Amount != -1_700_000 || es[1].Owner != 0 || es[1].Amount != -300_000 || es[2].Owner != f.buyer || es[2].Amount != 2*c1 ||
		es[0].Reverses != earn.ID {
		t.Fatalf("%+v", es)
	}
	if again, dup, err := f.s.ReverseEarn(rv, f.now); err != nil || !dup || len(again) != 3 {
		t.Fatalf("second: %+v %v %v", again, dup, err)
	}
	if _, _, err := f.s.AdjustCredits(CreditAdjustment{Owner: f.buyer, Amount: c1, Ref: "rev-2", Reason: "x", Actor: "y"}, f.now); !errors.Is(err, ErrRefConflict) {
		t.Fatalf("adjustment with a reversal's ref: %v", err)
	}
	if s := f.summary(f.buyer); s.Available != 11*c1 {
		t.Fatalf("buyer %+v", s)
	}
	if s := f.summary(f.seller); s.Pending != 0 || s.Available != 0 {
		t.Fatalf("seller %+v", s)
	}
	if p, _ := f.s.PlatformBalance(); p != 0 {
		t.Fatalf("platform %s", p)
	}
	if n, _ := f.s.MaturePending(f.now.Add(100*time.Hour), 10); n != 0 {
		t.Fatal("a reversed lot matured")
	}
	f.check()
	// An earn that is already available cannot be reversed.
	f.reserve("r:ok", c1)
	res, _ = f.s.SettleHold("r:ok", f.settlement(c1), pol, f.now)
	if _, err := f.s.MaturePending(f.now.Add(73*time.Hour), 10); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.s.ReverseEarn(CreditReversal{Entry: res.Entries[1].ID, Ref: "rev-3", Reason: "x", Actor: "y"}, f.now); !errors.Is(err, ErrNotReversible) {
		t.Fatalf("available earn: %v", err)
	}
	if _, _, err := f.s.ReverseEarn(CreditReversal{Entry: res.Entries[0].ID, Ref: "rev-4", Reason: "x", Actor: "y"}, f.now); !errors.Is(err, ErrNotReversible) {
		t.Fatalf("spend entry: %v", err)
	}
	if _, _, err := f.s.ReverseEarn(CreditReversal{Entry: 9999, Ref: "rev-5", Reason: "x", Actor: "y"}, f.now); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unknown entry: %v", err)
	}
	ev := f.events(credits.EventAdjusted)
	var d credits.AdjustedData
	_ = json.Unmarshal(ev[len(ev)-1].Data, &d)
	if d.Reverses != earn.ID || len(d.Entries) != 3 || ev[len(ev)-1].Owner != f.seller {
		t.Fatalf("%+v", d)
	}
	f.check()
}

func TestCreditFreezes(t *testing.T) {
	f := newCreditFix(t)
	f.grant(f.buyer, 10*c1)
	pol := credits.EarnPolicy{Pending: time.Hour}
	for i, node := range []int64{f.node, f.node2} {
		ref := fmt.Sprintf("r:f:%d", i)
		f.reserve(ref, c1)
		st := f.settlement(c1)
		st.NodeKey = node
		if _, err := f.s.SettleHold(ref, st, pol, f.now); err != nil {
			t.Fatal(err)
		}
	}
	nodeFz, dup, err := f.s.FreezeCredits(CreditFreeze{Owner: f.seller, NodeKey: f.node, Ref: "fz-node", Reason: "canary", Actor: "op"}, f.now)
	if err != nil || dup || nodeFz.Node != "tv" {
		t.Fatalf("%+v %v", nodeFz, err)
	}
	if s := f.summary(f.seller); s.Pending != 850_000 || s.Frozen != 850_000 {
		t.Fatalf("%+v", s)
	}
	if fr, _ := f.s.Frozen(f.seller, f.node); !fr {
		t.Fatal("node not frozen")
	}
	if fr, _ := f.s.Frozen(f.seller, f.node2); fr {
		t.Fatal("other node frozen")
	}
	ownerFz, _, err := f.s.FreezeCredits(CreditFreeze{Owner: f.seller, Ref: "fz-owner", Reason: "review", Actor: "op"}, f.now)
	if err != nil {
		t.Fatal(err)
	}
	if _, dup, _ := f.s.FreezeCredits(CreditFreeze{Owner: f.seller, Ref: "fz-owner", Reason: "review", Actor: "op"}, f.now); !dup {
		t.Fatal("not idempotent")
	}
	if fr, _ := f.s.Frozen(f.seller, f.node2); !fr {
		t.Fatal("owner freeze does not cover node2")
	}
	if n, _ := f.s.MaturePending(f.now.Add(2*time.Hour), 10); n != 0 {
		t.Fatal("frozen lots matured")
	}
	f.check()
	// Lifting the node freeze leaves its lot frozen: the owner freeze still covers it.
	if _, err := f.s.LiftFreeze(nodeFz.ID, "op", f.now); err != nil {
		t.Fatal(err)
	}
	if s := f.summary(f.seller); s.Frozen != 1_700_000 {
		t.Fatalf("after node lift %+v", s)
	}
	lifted, err := f.s.LiftFreeze(ownerFz.ID, "op", f.now)
	if err != nil || lifted.LiftedAt == nil || lifted.LiftedBy != "op" {
		t.Fatalf("%+v %v", lifted, err)
	}
	if again, err := f.s.LiftFreeze(ownerFz.ID, "someone else", f.now.Add(time.Minute)); err != nil || again.LiftedBy != "op" || !again.LiftedAt.Equal(*lifted.LiftedAt) {
		t.Fatalf("second lift: %+v %v", again, err)
	}
	if _, err := f.s.LiftFreeze(999, "op", f.now); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unknown freeze: %v", err)
	}
	if n, _ := f.s.MaturePending(f.now.Add(2*time.Hour), 10); n != 2 {
		t.Fatal("lots did not mature after the lift")
	}
	act, _ := f.s.CreditFreezes(true, 10)
	all, _ := f.s.CreditFreezes(false, 10)
	if len(act) != 0 || len(all) != 2 {
		t.Fatalf("active %d all %d", len(act), len(all))
	}
	fz, un := f.events(credits.EventFrozen), f.events(credits.EventUnfrozen)
	var d credits.FreezeData
	_ = json.Unmarshal(fz[0].Data, &d)
	if len(fz) != 2 || len(un) != 2 || d.Lots != 1 || d.Amount != 850_000 || d.Node != f.node {
		t.Fatalf("frozen %+v unfrozen %d", d, len(un))
	}
	_ = json.Unmarshal(un[1].Data, &d)
	if d.Lots != 2 || d.Amount != 1_700_000 {
		t.Fatalf("unfrozen %+v", d)
	}
	// A node key that is not the owner's.
	if _, _, err := f.s.FreezeCredits(CreditFreeze{Owner: f.buyer, NodeKey: f.node, Ref: "fz-x", Reason: "r", Actor: "a"}, f.now); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("foreign node: %v", err)
	}
	f.check()
}

func TestCreditCanary(t *testing.T) {
	f := newCreditFix(t)
	row, dup, err := f.s.RecordCanary(CanaryResult{NodeKey: f.node, Model: "stub-embed", OK: true, LatencyMS: 12.5, Ref: "c-1"}, f.now)
	if err != nil || dup || row.Owner != f.seller || row.Node != "tv" || row.Freeze != 0 {
		t.Fatalf("%+v %v", row, err)
	}
	row, _, err = f.s.RecordCanary(CanaryResult{NodeKey: f.node, Model: "stub-embed", OK: false, LatencyMS: 0.1, Reason: "wrong answer", Ref: "c-2"}, f.now)
	if err != nil || row.Freeze == 0 {
		t.Fatalf("%+v %v", row, err)
	}
	if _, dup, _ := f.s.RecordCanary(CanaryResult{NodeKey: f.node, Model: "stub-embed", Ref: "c-2"}, f.now); !dup {
		t.Fatal("not idempotent")
	}
	if ok, why, _ := f.s.CanEarn(f.seller, f.buyer, f.node, c1, credits.EarnPolicy{}, f.now); ok || why != credits.ReleaseFrozen {
		t.Fatalf("CanEarn %v %s", ok, why)
	}
	fz, _ := f.s.CreditFreezes(true, 10)
	if len(fz) != 1 || fz[0].Actor != "canary" || fz[0].Ref != "canary:c-2" || fz[0].Reason != "wrong answer" || fz[0].NodeKey != f.node {
		t.Fatalf("%+v", fz)
	}
	rs, _ := f.s.CanaryResults(10)
	if len(rs) != 2 || rs[0].Ref != "c-2" || rs[0].OK {
		t.Fatalf("%+v", rs)
	}
	ev := f.events(credits.EventCanary)
	if len(ev) != 2 || ev[1].Owner != f.seller || ev[1].ID != DerivedEventID(credits.EventCanary, "c-2") {
		t.Fatalf("%+v", ev)
	}
	if _, _, err := f.s.RecordCanary(CanaryResult{NodeKey: 9999, Model: "m", Ref: "c-3"}, f.now); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unknown node: %v", err)
	}
}

func TestCreditFeedsAndReports(t *testing.T) {
	f := newCreditFix(t)
	f.grant(f.buyer, 50*c1)
	for i := 0; i < 5; i++ {
		ref := fmt.Sprintf("r:feed:%d", i)
		f.reserve(ref, 2*c1)
		if _, err := f.s.SettleHold(ref, f.settlement(2*c1), credits.EarnPolicy{}, f.now); err != nil {
			t.Fatal(err)
		}
	}
	// Owner history, newest first, paged.
	page, _ := f.s.CreditEntries(f.buyer, 0, 4)
	if len(page) != 4 || page[0].ID < page[1].ID || page[0].Kind != credits.KindSpend || page[0].Node != "" {
		t.Fatalf("%+v", page)
	}
	rest, _ := f.s.CreditEntries(f.buyer, page[3].ID, 50)
	if len(rest) != 2 || rest[1].Kind != credits.KindGrant {
		t.Fatalf("%+v", rest)
	}
	// Operator feed, oldest first.
	all, _ := f.s.CreditEntriesAfter(0, 1000, AllOwners)
	if len(all) != 16 || all[0].Kind != credits.KindGrant {
		t.Fatalf("%d entries", len(all))
	}
	tail, _ := f.s.CreditEntriesAfter(all[13].ID, 1000, AllOwners)
	if len(tail) != 2 {
		t.Fatalf("%d", len(tail))
	}
	mine, _ := f.s.CreditEntriesAfter(0, 1000, f.seller)
	if len(mine) != 5 {
		t.Fatalf("%d", len(mine))
	}
	bal, _ := f.s.CreditBalances(-1, 100)
	if len(bal) < 4 || bal[0].Owner != 0 || bal[0].Available != 1_500_000 || bal[0].Entries != 1_500_000 {
		t.Fatalf("%+v", bal)
	}
	for _, b := range bal {
		if b.Entries != b.Available+b.Held+b.Pending+b.Frozen {
			t.Fatalf("%+v", b)
		}
	}
	if b, _ := f.s.CreditBalances(f.buyer, 1); len(b) != 1 || b[0].Owner != f.seller {
		t.Fatalf("%+v", b)
	}
	d, err := f.s.CreditDaily(f.buyer, f.now.AddDate(0, 0, -30))
	if err != nil || len(d.Spend) != 1 || d.Spend[0].Requests != 5 || d.Spend[0].Spent != 10*c1 || d.Spend[0].Day != "2026-11-23" {
		t.Fatalf("%+v %v", d, err)
	}
	d, _ = f.s.CreditDaily(f.seller, f.now.AddDate(0, 0, -30))
	if len(d.Earn) != 1 || d.Earn[0].Node != "tv" || d.Earn[0].Earned != 8_500_000 || d.Earn[0].Fee != 1_500_000 || d.Earn[0].Requests != 5 {
		t.Fatalf("%+v", d)
	}
	iss, held, pend, plat, err := f.s.CreditTotals()
	if err != nil || iss != 50*c1 || held != 0 || pend != 0 || plat != 1_500_000 {
		t.Fatalf("%s %s %s %s %v", iss, held, pend, plat, err)
	}
	if id, o, err := f.s.NodeKeyByName("tv"); err != nil || id != f.node || o != f.seller {
		t.Fatalf("%d %d %v", id, o, err)
	}
}

// The listing-priced market keeps the credit invariants too (entries for every capture, no events).
func TestCreditLegacyCapturesWriteEntries(t *testing.T) {
	f := newCreditFix(t)
	if err := f.s.Grant(f.buyer, 10*c1, "g", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Reserve(HoldRequest{Ref: "l:1", Buyer: f.buyer, KeyName: "k", Model: "m", Source: HoldRelay, Amount: 2 * c1, FeeBps: 1500,
		ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Capture("l:1", Settlement{Seller: f.seller, Node: "tv", Amount: c1}); err != nil {
		t.Fatal(err)
	}
	f.check()
	if _, err := f.s.Reserve(HoldRequest{Ref: "t:1", Buyer: f.buyer, KeyName: "k", Model: "m", Source: HoldDirect, Amount: 3 * c1, Unit: c1, Uses: 3, FeeBps: 1500,
		Seller: f.seller, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.CaptureUse("t:1", 1, c1, true); err != nil {
		t.Fatal(err)
	}
	f.check()
	if _, err := f.s.Refund("t:1", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.CaptureLateUse("t:1", 2, c1, true); err != nil {
		t.Fatal(err)
	}
	f.check()
	if n := len(f.events(credits.EventSettled)) + len(f.events(credits.EventReleased)); n != 0 {
		t.Fatalf("%d credit hold events from the listing market", n)
	}
	es, _ := f.s.CreditEntries(f.seller, 0, 10)
	if len(es) != 3 {
		t.Fatalf("%+v", es)
	}
}

// A database from before the credits ledger: the ledger tables are rebuilt with the new kinds, keeping rows and
// ids, holds gain their columns, and opening balances make the sums hold.
func TestCreditMigrationsOnOldDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	old := ownerSchema + listingSchema + marketSchema
	for _, r := range ledgerKindRebuilds {
		old = strings.Replace(old, r.new, r.old, 1)
	}
	if strings.Contains(old, "'pending'") || strings.Contains(old, "'mature'") {
		t.Fatal("old schema still has the new kinds")
	}
	for _, q := range []string{
		`CREATE TABLE meta (k TEXT PRIMARY KEY, v TEXT NOT NULL)`, old,
		`INSERT INTO owners(id,name,created_at) VALUES(1,'home',1),(2,'alice',1),(3,'bob',1)`,
		`INSERT INTO ledger_accounts(id,kind,owner_id,balance) VALUES(1,'issuance',0,-10000000),(2,'platform',0,150000),(3,'holds',0,2000000),(4,'wallet',1,0),
			(5,'wallet',2,7000000),(6,'wallet',3,850000)`,
		`INSERT INTO ledger_tx(id,kind,ref,hold_id,memo,created_at) VALUES(1,'grant','grant:x',NULL,'',1),(2,'reserve','reserve:h1',1,'',1),
			(3,'reserve','reserve:h2',2,'',1),(4,'capture','capture:h1',1,'',1)`,
		`INSERT INTO ledger_entries(tx_id,account_id,amount,created_at) VALUES(1,1,-10000000,1),(1,5,10000000,1),(2,5,-1000000,1),(2,3,1000000,1),
			(3,5,-2000000,1),(3,3,2000000,1),(4,3,-1000000,1),(4,6,850000,1),(4,2,150000,1)`,
		`INSERT INTO holds(id,ref,base_ref,buyer_owner,key_id,key_name,model,source,amount,fee_bps,state,created_at,expires_at,captured)
			VALUES(1,'h1','h1',2,0,'k','m','relay',1000000,1500,'captured',1,1,1000000),(2,'h2','h2',2,0,'k','m','relay',2000000,1500,'held',1,9999999999999,0)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%v: %.80s", err, q)
		}
	}
	db.Close()
	s, err := Open(path, "")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var acc, txs string
	_ = s.DB().QueryRow(`SELECT sql FROM sqlite_master WHERE name='ledger_accounts'`).Scan(&acc)
	_ = s.DB().QueryRow(`SELECT sql FROM sqlite_master WHERE name='ledger_tx'`).Scan(&txs)
	if !strings.Contains(acc, "'pending'") || !strings.Contains(txs, "'mature'") {
		t.Fatalf("not rebuilt:\n%s\n%s", acc, txs)
	}
	var n int
	_ = s.DB().QueryRow(`SELECT COUNT(*) FROM ledger_accounts`).Scan(&n)
	if n != 6 {
		t.Fatalf("%d accounts", n)
	}
	if err := s.CreditCheck(); err != nil {
		t.Fatal(err)
	}
	es, _ := s.CreditEntriesAfter(0, 100, AllOwners)
	got := map[string]credits.Micro{}
	for _, e := range es {
		got[e.Ref] = e.Amount
	}
	// alice: wallet 7 + held 2 = 9; bob 0.85; platform 0.15.
	if len(es) != 3 || got["open:2"] != 9*c1 || got["open:3"] != 850_000 || got["open:0"] != 150_000 {
		t.Fatalf("%v", got)
	}
	// The rebuilt tables work with foreign keys on: the old hold settles, new kinds post.
	if _, err := s.Refund("h2", ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AdjustCredits(CreditAdjustment{Owner: 2, Amount: c1, Ref: "a", Reason: "r", Actor: "t"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := s.CreditCheck(); err != nil {
		t.Fatal(err)
	}
	h, _ := s.HoldByRef("h1")
	if h.SizeClass != "" || h.NodeKey != 0 {
		t.Fatalf("%+v", h)
	}
	s.Close()
	// Opening again runs nothing twice.
	s2, err := Open(path, "")
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if err := s2.CreditCheck(); err != nil {
		t.Fatal(err)
	}
}

// Reserve with an earn policy refuses a credit hold whose own size-class earn would cross the pair or daily cap,
// counting the seller's credit holds still running, so no request is served and then released earn_cap.
func TestCreditReserveChecksEarnCap(t *testing.T) {
	f := newCreditFix(t)
	f.now = time.Now().UTC() // Reserve counts today's earnings at the wall clock
	f.grant(f.buyer, 100*c1)
	pol := credits.EarnPolicy{MaxPerDay: 10 * c1, PairShare: 25} // pair cap 2.5 credits
	req := func(ref string, amount credits.Micro, class credits.SizeClass) HoldRequest {
		r := f.req(ref, amount)
		r.SizeClass, r.EarnPolicy = class, &pol
		return r
	}
	f.reserve("r:cap:0", c1)
	if res, err := f.s.SettleHold("r:cap:0", f.settlement(c1), pol, f.now); err != nil || !res.Settled { // pair at 0.85
		t.Fatalf("%+v %v", res, err)
	}
	// An M request (4 credits, earn 3.4) passes an S-price check but would cross the pair cap: refused up front.
	if ok, _, _ := f.s.CanEarn(f.seller, f.buyer, f.node, c1, pol, f.now); !ok {
		t.Fatal("S check refused")
	}
	if _, err := f.s.Reserve(req("r:cap:m", 4*c1, credits.SizeM)); !errors.Is(err, ErrEarnCap) {
		t.Fatalf("M over the pair cap: %v", err)
	}
	if _, err := f.s.HoldByRef("r:cap:m"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("refused hold stored: %v", err)
	}
	// S fits (0.85 + 0.85); a second S while the first still runs would make 2.55: refused.
	if _, err := f.s.Reserve(req("r:cap:s1", c1, credits.SizeS)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Reserve(req("r:cap:s2", c1, credits.SizeS)); !errors.Is(err, ErrEarnCap) {
		t.Fatalf("running hold not counted: %v", err)
	}
	if _, err := f.s.ReleaseHold("r:cap:s1", credits.ReleaseNotServed, f.now); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Reserve(req("r:cap:s3", c1, credits.SizeS)); err != nil {
		t.Fatalf("after the release: %v", err)
	}
	if s := f.summary(f.buyer); s.Available != 98*c1 || s.Held != c1 {
		t.Fatalf("buyer %+v", s)
	}
	// Daily cap: an L request (16 credits, earn 13.6) from another buyer is over 10 a day.
	other := f.owner("other")
	f.grant(other, 50*c1)
	r := req("r:cap:l", 16*c1, credits.SizeL)
	r.Buyer = other
	if _, err := f.s.Reserve(r); !errors.Is(err, ErrEarnCap) {
		t.Fatalf("L over the daily cap: %v", err)
	}
	// A running request counts toward the daily cap as well: 0.85 settled + 0.85 running + 8.5 is over 10.
	daily := credits.EarnPolicy{MaxPerDay: 10 * c1}
	r = req("r:cap:day", 10*c1, credits.SizeL)
	r.Buyer, r.EarnPolicy = other, &daily
	if _, err := f.s.Reserve(r); !errors.Is(err, ErrEarnCap) {
		t.Fatalf("running hold not counted toward the daily cap: %v", err)
	}
	r.Amount = 9 * c1 // 0.85 + 0.85 + 7.65 fits
	if _, err := f.s.Reserve(r); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.ReleaseHold("r:cap:day", credits.ReleaseNotServed, f.now); err != nil {
		t.Fatal(err)
	}
	// Without a policy (the legacy market) nothing changes.
	if _, err := f.s.Reserve(f.req("r:cap:nopol", 4*c1)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.ReleaseHold("r:cap:nopol", credits.ReleaseNotServed, f.now); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.ReleaseHold("r:cap:s3", credits.ReleaseNotServed, f.now); err != nil {
		t.Fatal(err)
	}
	f.check()
}

// A failed canary freezes the probed node's lots and stops new earnings on every node key of its owner (a device
// re-enrolled under a new key included) until an operator lifts it.
func TestCreditCanaryStopsEveryKeyOfTheOwner(t *testing.T) {
	f := newCreditFix(t)
	f.grant(f.buyer, 10*c1)
	pol := credits.EarnPolicy{Pending: time.Hour}
	f.reserve("r:cn:0", c1)
	st := f.settlement(c1)
	st.NodeKey = f.node2
	if res, err := f.s.SettleHold("r:cn:0", st, pol, f.now); err != nil || !res.Settled {
		t.Fatalf("%+v %v", res, err)
	}
	row, _, err := f.s.RecordCanary(CanaryResult{NodeKey: f.node, Model: "stub-embed", OK: false, Reason: "wrong answer", Ref: "cn-1"}, f.now)
	if err != nil || row.Freeze == 0 {
		t.Fatalf("%+v %v", row, err)
	}
	reenrolled := f.nodeKey("tv-again", f.seller)
	for _, k := range []int64{f.node, f.node2, reenrolled} {
		if fr, _ := f.s.Frozen(f.seller, k); !fr {
			t.Fatalf("node key %d may still earn", k)
		}
	}
	if fr, _ := f.s.Frozen(f.seller2, 0); fr {
		t.Fatal("another owner frozen")
	}
	r := f.req("r:cn:1", c1)
	r.NodeKey, r.EarnPolicy = reenrolled, &pol
	if _, err := f.s.Reserve(r); !errors.Is(err, ErrEarnFrozen) {
		t.Fatalf("re-enrolled key: %v", err)
	}
	// Only the probed node's lots freeze: node2's earlier lot stays pending.
	if s := f.summary(f.seller); s.Frozen != 0 || s.Pending != 850_000 {
		t.Fatalf("%+v", s)
	}
	if _, err := f.s.LiftFreeze(row.Freeze, "op", f.now); err != nil {
		t.Fatal(err)
	}
	if fr, _ := f.s.Frozen(f.seller, reenrolled); fr {
		t.Fatal("still frozen after the lift")
	}
	f.check()
}

// Pair-level detail is cut after the retention window: old entries lose the counterparty (amounts and the
// ledger check stay), old per-pair earn counters go, and recent ones are kept.
func TestCreditPruneCreditDetail(t *testing.T) {
	f := newCreditFix(t)
	f.grant(f.buyer, 10*c1)
	old := f.now.AddDate(0, 0, -200)
	f.reserve("r:old", c1)
	if res, err := f.s.SettleHold("r:old", f.settlement(c1), credits.EarnPolicy{}, old); err != nil || !res.Settled {
		t.Fatalf("%+v %v", res, err)
	}
	f.reserve("r:new", c1)
	if res, err := f.s.SettleHold("r:new", f.settlement(c1), credits.EarnPolicy{}, f.now); err != nil || !res.Settled {
		t.Fatalf("%+v %v", res, err)
	}
	n, p, err := f.s.PruneCreditDetail(90, f.now)
	if err != nil || n != 2 || p != 1 {
		t.Fatalf("pruned entries %d pairs %d: %v", n, p, err)
	}
	var withPair, oldPairs, newPairs int
	_ = f.s.db.QueryRow(`SELECT COUNT(*) FROM credit_entries WHERE counterparty<>0 AND ref LIKE 'settle:r:old:%'`).Scan(&withPair)
	_ = f.s.db.QueryRow(`SELECT COUNT(*) FROM credit_earn_daily WHERE day=?`, dayOf(old)).Scan(&oldPairs)
	_ = f.s.db.QueryRow(`SELECT COUNT(*) FROM credit_earn_daily WHERE day=?`, dayOf(f.now)).Scan(&newPairs)
	if withPair != 0 || oldPairs != 0 || newPairs != 1 {
		t.Fatalf("old entries with a counterparty %d, old pair rows %d, today's %d", withPair, oldPairs, newPairs)
	}
	var recent int
	_ = f.s.db.QueryRow(`SELECT COUNT(*) FROM credit_entries WHERE counterparty<>0 AND ref LIKE 'settle:r:new:%'`).Scan(&recent)
	if recent != 2 {
		t.Fatalf("recent entries cut: %d with a counterparty", recent)
	}
	if n, p, _ := f.s.PruneCreditDetail(90, f.now); n != 0 || p != 0 {
		t.Fatal("second run changed rows")
	}
	f.check()
}
