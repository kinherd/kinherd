// SPDX-License-Identifier: Apache-2.0

package store

import (
	"errors"
	"math/rand/v2"
	"strconv"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/credits"
)

// TestLedgerModel runs random grants, reservations, captures, refunds and expiry sweeps for three buyers against a
// model, and checks it after every step. Each buyer's available balance and held amount must match. A reservation
// beyond the available balance fails and leaves nothing. A hold settles once: a later capture or refund is
// ErrNotHeld. A capture takes at most the reservation, and the rest goes back. A sweep refunds exactly the held
// holds past their expiry. Money is conserved: what the seller and the platform received equals what was
// captured. The ledger checks (LedgerCheck, CreditCheck) pass throughout.
func TestLedgerModel(t *testing.T) {
	for seed := uint64(1); seed <= 3; seed++ {
		r := rand.New(rand.NewPCG(seed, 19))
		s := open(t)
		base := time.Now()
		now := base
		type mh struct {
			buyer   int
			amount  credits.Micro
			expires time.Time
			held    bool
		}
		var buyers []int64
		avail, held := make([]credits.Micro, 3), make([]credits.Micro, 3)
		for i := 0; i < 3; i++ {
			o, err := s.CreateOwner("b" + strconv.Itoa(i))
			if err != nil {
				t.Fatal(err)
			}
			buyers = append(buyers, o.ID)
		}
		holds := map[string]*mh{}
		var refs []string
		var captured credits.Micro
		for step := 0; step < 120; step++ {
			what := ""
			switch op := r.IntN(10); {
			case op < 2:
				b, amt := r.IntN(3), credits.Micro(r.IntN(3000))
				what = "grant"
				if err := s.Grant(buyers[b], amt, "g"+strconv.Itoa(step), ""); err != nil {
					t.Fatal(err)
				}
				avail[b] += amt
			case op < 5:
				b, amt := r.IntN(3), credits.Micro(1+r.IntN(2000))
				ref := "h" + strconv.Itoa(step)
				req := hold(ref, buyers[b], amt)
				req.ExpiresAt = now.Add(time.Duration(1+r.IntN(60)) * time.Second)
				_, err := s.Reserve(req)
				what = "reserve " + ref
				if amt > avail[b] {
					if !errors.Is(err, ErrInsufficient) {
						t.Fatalf("seed %d step %d: reserve %d with %d available: %v", seed, step, amt, avail[b], err)
					}
					break
				}
				if err != nil {
					t.Fatalf("seed %d step %d: reserve: %v", seed, step, err)
				}
				avail[b], held[b] = avail[b]-amt, held[b]+amt
				holds[ref], refs = &mh{buyer: b, amount: amt, expires: req.ExpiresAt, held: true}, append(refs, ref)
			case op < 7 && len(refs) > 0:
				ref := refs[r.IntN(len(refs))]
				h, amt := holds[ref], credits.Micro(1+r.IntN(2500))
				got, err := s.Capture(ref, Settlement{Seller: HomeOwner, Node: "tv", Listing: 1, Amount: amt})
				what = "capture " + ref
				if !h.held {
					if !errors.Is(err, ErrNotHeld) {
						t.Fatalf("seed %d step %d: capture of a settled hold: %v", seed, step, err)
					}
					break
				}
				take := min(amt, h.amount)
				if err != nil || got.State != HoldCaptured || got.Captured != take {
					t.Fatalf("seed %d step %d: capture %d of %d: %+v %v", seed, step, amt, h.amount, got, err)
				}
				h.held = false
				held[h.buyer] -= h.amount
				avail[h.buyer] += h.amount - take
				captured += take
			case op < 8 && len(refs) > 0:
				ref := refs[r.IntN(len(refs))]
				h := holds[ref]
				got, err := s.Refund(ref, "")
				what = "refund " + ref
				if !h.held {
					if !errors.Is(err, ErrNotHeld) {
						t.Fatalf("seed %d step %d: refund of a settled hold: %v", seed, step, err)
					}
					break
				}
				if err != nil || got.State != HoldRefunded {
					t.Fatalf("seed %d step %d: refund: %+v %v", seed, step, got, err)
				}
				h.held = false
				held[h.buyer] -= h.amount
				avail[h.buyer] += h.amount
			default:
				now = now.Add(time.Duration(r.IntN(30)) * time.Second)
				n, err := s.ExpireHolds(now, time.Time{})
				what = "sweep"
				want := 0
				for _, h := range holds {
					if h.held && h.expires.Before(now) {
						want++
						h.held = false
						held[h.buyer] -= h.amount
						avail[h.buyer] += h.amount
					}
				}
				if err != nil || n != want {
					t.Fatalf("seed %d step %d: sweep refunded %d (%v), model %d", seed, step, n, err, want)
				}
			}
			for i, id := range buyers {
				o, err := s.Owner(id)
				if err != nil || o.Balance != avail[i] || o.Held != held[i] {
					t.Fatalf("seed %d step %d after %s: buyer %d balance %d held %d (%v), model %d %d", seed, step, what, i, o.Balance, o.Held, err, avail[i], held[i])
				}
			}
			seller, _ := s.Balance(HomeOwner)
			platform, _ := s.PlatformBalance()
			if seller+platform != captured {
				t.Fatalf("seed %d step %d after %s: seller %d + platform %d != captured %d", seed, step, what, seller, platform, captured)
			}
			checkLedger(t, s)
		}
	}
}
