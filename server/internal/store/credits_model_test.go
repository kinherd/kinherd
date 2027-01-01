// SPDX-License-Identifier: Apache-2.0

// SPDX-License-Identifier: Apache-2.0

package store

import (
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/credits"
)

// TestCreditModel runs random grants, adjustments, credit holds, settlements, releases, expiries, maturing,
// freezes, lifts, canary failures and reversals against a model and compares every owner after every step.
func TestCreditModel(t *testing.T) {
	seen := map[string]int{}
	for seed := uint64(1); seed <= 12; seed++ {
		r := rand.New(rand.NewPCG(seed, 7))
		f := newCreditFix(t)
		now := time.Now()
		pol := credits.EarnPolicy{Pending: 3 * time.Hour, MaxPerDay: 40 * c1, PairShare: 60}
		if seed%2 == 0 { // the daily cap alone, tight enough to be reached by running holds
			pol.MaxPerDay, pol.PairShare = 9*c1, 0
		}
		own := []int64{f.buyer, f.seller, f.seller2}
		nodes := [][]int64{{f.nodeKey("b1", own[0])}, {f.node, f.node2}, {f.nodeKey("s2", own[2])}}
		type lot struct {
			entry, node   int64
			seller, buyer int
			earn, price   credits.Micro
			due           time.Time
			state         string
			freeze        int64
		}
		type mhold struct {
			ref           string
			buyer, seller int
			node          int64
			amount        credits.Micro
			exp           time.Time
			open          bool
		}
		type mfreeze struct {
			id, node int64
			owner    int
			canary   bool
			active   bool
		}
		avail := make([]credits.Micro, 3)
		var platform credits.Micro
		var lots []*lot
		var holds []*mhold
		var fzs []*mfreeze
		day := map[string]credits.Micro{} // day/seller, day/seller/buyer
		isFrozen := func(o int, n int64) bool {
			for _, z := range fzs {
				if z.active && z.owner == o && (z.node == 0 || z.node == n || z.canary) {
					return true
				}
			}
			return false
		}
		capped := func(s, b int, earn credits.Micro, at time.Time, withHeld bool) bool {
			d := dayOf(at)
			a, p := day[fmt.Sprint(d, s)]+earn, day[fmt.Sprint(d, s, "/", b)]+earn
			if withHeld {
				for _, h := range holds {
					if h.open && h.seller == s {
						e, _ := credits.Split(h.amount, 1500)
						a += e
						if h.buyer == b {
							p += e
						}
					}
				}
			}
			return a > pol.MaxPerDay || (pol.PairCap() > 0 && p > pol.PairCap())
		}
		for step := 0; step < 250; step++ {
			what := ""
			switch op := r.IntN(16); {
			case op < 2:
				o, amt := r.IntN(3), credits.Micro(1+r.IntN(20_000_000))
				what = "grant"
				if _, _, err := f.s.GrantCredits(CreditGrant{Owner: own[o], Amount: amt, Ref: fmt.Sprint("g", step), Actor: "t"}, now); err != nil {
					t.Fatal(err)
				}
				avail[o] += amt
			case op == 2:
				o, amt := r.IntN(3), credits.Micro(r.IntN(10_000_000)-7_000_000)
				if amt == 0 {
					continue
				}
				what = "adjust"
				_, _, err := f.s.AdjustCredits(CreditAdjustment{Owner: own[o], Amount: amt, Ref: fmt.Sprint("a", step), Reason: "r", Actor: "t"}, now)
				if avail[o]+amt < 0 {
					if !errors.Is(err, ErrInsufficient) {
						t.Fatalf("adjust below 0: %v", err)
					}
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				avail[o] += amt
			case op < 8:
				b, s := r.IntN(3), r.IntN(3)
				n := nodes[s][r.IntN(len(nodes[s]))]
				amt := credits.Micro(1 + r.IntN(9_000_000))
				h := &mhold{ref: fmt.Sprintf("h%d", step), buyer: b, seller: s, node: n, amount: amt, exp: now.Add(time.Duration(1+r.IntN(300)) * time.Minute), open: true}
				_, err := f.s.Reserve(HoldRequest{Ref: h.ref, Buyer: own[b], Model: "m", Source: HoldRelay, Amount: amt, FeeBps: 1500, ExpiresAt: h.exp,
					Seller: own[s], NodeKey: n, Node: "n", SizeClass: credits.SizeS, EarnPolicy: &pol})
				e, _ := credits.Split(amt, 1500)
				var want error
				switch {
				case s != b && isFrozen(s, n):
					want = ErrEarnFrozen
				case s != b && capped(s, b, e, time.Now(), true):
					want = ErrEarnCap
				case amt > avail[b]:
					want = ErrInsufficient
				}
				what = fmt.Sprint("reserve ", h.ref, " want ", want)
				if want != nil {
					seen["refused:"+want.Error()]++
				}
				if !errors.Is(err, want) && !(err == nil && want == nil) {
					t.Fatalf("seed %d step %d %s: %v", seed, step, what, err)
				}
				if want == nil {
					avail[b] -= amt
					holds = append(holds, h)
				}
			case op < 12 && len(holds) > 0:
				h := holds[max(0, len(holds)-1-r.IntN(4))]
				same := r.IntN(12) == 0
				price := credits.Micro(1 + r.IntN(10_000_000))
				what = "settle " + h.ref
				res, err := f.s.SettleHold(h.ref, CreditSettlement{Seller: own[h.seller], NodeKey: h.node, Node: "n", Price: price, SameNetwork: same,
					SellerSince: now.AddDate(-1, 0, 0)}, pol, now)
				if !h.open {
					if !errors.Is(err, ErrNotHeld) {
						t.Fatalf("settle twice: %v", err)
					}
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				h.open = false
				price = min(price, h.amount)
				e, fee := credits.Split(price, 1500)
				why := ""
				switch {
				case h.seller == h.buyer:
					why = credits.ReleaseOwn
				case same:
					why = credits.ReleaseSameNetwork
				case isFrozen(h.seller, h.node):
					why = credits.ReleaseFrozen
				case capped(h.seller, h.buyer, e, now, false):
					why = credits.ReleaseEarnCap
				}
				if res.Reason != why || res.Settled != (why == "") {
					t.Fatalf("seed %d step %d settle: %+v, model %q", seed, step, res, why)
				}
				seen["settle:"+why]++
				if why != "" {
					avail[h.buyer] += h.amount
					break
				}
				avail[h.buyer] += h.amount - price
				platform += fee
				d := dayOf(now)
				day[fmt.Sprint(d, h.seller)] += e
				day[fmt.Sprint(d, h.seller, "/", h.buyer)] += e
				if e > 0 {
					for _, x := range res.Entries {
						if x.Kind == credits.KindEarn {
							lots = append(lots, &lot{entry: x.ID, node: h.node, seller: h.seller, buyer: h.buyer, earn: e, price: price,
								due: time.UnixMilli(now.UnixMilli()).Add(pol.Pending), state: credits.LotPending})
						}
					}
				}
			case op == 12:
				now = now.Add(time.Duration(r.IntN(100)) * time.Minute)
				what = "time"
				if _, err := f.s.ExpireHolds(now, time.Time{}); err != nil {
					t.Fatal(err)
				}
				for _, h := range holds {
					if h.open && h.exp.UnixMilli() < now.UnixMilli() {
						h.open = false
						avail[h.buyer] += h.amount
					}
				}
				if _, err := f.s.MaturePending(now, 1000); err != nil {
					t.Fatal(err)
				}
				for _, l := range lots {
					if l.state == credits.LotPending && !l.due.After(now) {
						l.state = credits.LotAvailable
						avail[l.seller] += l.earn
					}
				}
			case op == 13:
				o := r.IntN(3)
				n := int64(0)
				if r.IntN(2) == 0 {
					n = nodes[o][r.IntN(len(nodes[o]))]
				}
				z := &mfreeze{owner: o, node: n, active: true}
				if n != 0 && r.IntN(3) == 0 {
					row, _, err := f.s.RecordCanary(CanaryResult{NodeKey: n, Model: "m", OK: false, Ref: fmt.Sprint("c", step)}, now)
					if err != nil {
						t.Fatal(err)
					}
					z.id, z.canary = row.Freeze, true
				} else {
					row, _, err := f.s.FreezeCredits(CreditFreeze{Owner: own[o], NodeKey: n, Ref: fmt.Sprint("f", step), Reason: "r", Actor: "t"}, now)
					if err != nil {
						t.Fatal(err)
					}
					z.id = row.ID
				}
				what = "freeze"
				fzs = append(fzs, z)
				for _, l := range lots {
					if l.state == credits.LotPending && l.seller == o && (n == 0 || l.node == n) {
						l.state, l.freeze = credits.LotFrozen, z.id
					}
				}
			case op == 14 && len(fzs) > 0:
				z := fzs[r.IntN(len(fzs))]
				if r.IntN(2) == 0 {
					for _, x := range fzs {
						if x.active {
							z = x
						}
					}
				}
				what = "lift"
				if _, err := f.s.LiftFreeze(z.id, "t", now); err != nil {
					t.Fatal(err)
				}
				if !z.active {
					break
				}
				z.active = false
				for _, l := range lots {
					if l.state != credits.LotFrozen || l.freeze != z.id {
						continue
					}
					l.state, l.freeze = credits.LotPending, 0
					for _, x := range fzs {
						if x.active && x.owner == l.seller && (x.node == 0 || x.node == l.node) {
							l.state, l.freeze = credits.LotFrozen, x.id
							break
						}
					}
				}
			case op == 15 && len(lots) > 0:
				l := lots[max(0, len(lots)-1-r.IntN(6))]
				what = "reverse"
				_, _, err := f.s.ReverseEarn(CreditReversal{Entry: l.entry, Ref: fmt.Sprint("r", step), Reason: "r", Actor: "t"}, now)
				if l.state != credits.LotPending && l.state != credits.LotFrozen {
					if !errors.Is(err, ErrNotReversible) {
						t.Fatalf("reverse %s: %v", l.state, err)
					}
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				l.state = credits.LotReversed
				platform -= l.price - l.earn
				avail[l.buyer] += l.price
			default:
				continue
			}
			for i, id := range own {
				var held, pend, frz credits.Micro
				for _, h := range holds {
					if h.open && h.buyer == i {
						held += h.amount
					}
				}
				for _, l := range lots {
					if l.seller == i && l.state == credits.LotPending {
						pend += l.earn
					}
					if l.seller == i && l.state == credits.LotFrozen {
						frz += l.earn
					}
				}
				sum, err := f.s.CreditSummary(id, pol, now)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					t.Fatal(err)
				}
				if sum.Available != avail[i] || sum.Held != held || sum.Pending != pend || sum.Frozen != frz {
					t.Fatalf("seed %d step %d after %s: owner %d %+v, model %v %v %v %v", seed, step, what, i, sum, avail[i], held, pend, frz)
				}
			}
			if p, _ := f.s.PlatformBalance(); p != platform {
				t.Fatalf("seed %d step %d after %s: platform %s model %s", seed, step, what, p, platform)
			}
			f.check()
		}
	}
	t.Logf("12 seeds x 250 steps ok; outcomes %v", seen)
}
