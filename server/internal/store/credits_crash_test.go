// SPDX-License-Identifier: Apache-2.0

package store

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/credits"
)

// crash opens what a killed hub leaves behind: a copy of its database files as they are now. The old one is closed only
// afterwards, so that nothing it does then counts.
func crash(t *testing.T, s *Store, dir string, n int) *Store {
	t.Helper()
	var old string
	if err := s.db.QueryRow(`SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&old); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, fmt.Sprintf("%d.db", n))
	for _, part := range []string{"", "-wal"} {
		b, err := os.ReadFile(old + part)
		if err == nil {
			err = os.WriteFile(path+part, b, 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	next, err := Open(path, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(s.Close(), os.Remove(old)); err != nil {
		t.Fatal(err)
	}
	return next
}

// 1,000 histories of holds, charges, releases and crashes. After a crash the next start gives back every amount held for a
// relayed run, once; a run that was charged stays charged, and a ticket's amount stays held for its uses. The ledger sums to
// zero throughout, and each amount ends in one event.
func TestCrashesGiveHeldCreditsBack(t *testing.T) {
	const workers, histories = 8, 125
	for w := range workers {
		t.Run(fmt.Sprint(w), func(t *testing.T) {
			t.Parallel()
			r := rand.New(rand.NewPCG(uint64(w), 11))
			dir := t.TempDir()
			s, err := Open(filepath.Join(dir, "0.db"), "")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { s.Close() }()
			ok := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			seller, err := s.CreateOwner("seller")
			ok(err)
			type run struct {
				ref    string
				amount credits.Micro
				left   int  // uses of a ticket, 0: a relayed run
				old    bool // of the older mode, without a size class
				open   bool
			}
			crashes, settled, released, events := 0, 0, 0, 0
			for n := range histories {
				buyer, err := s.CreateOwner(fmt.Sprint("buyer", n))
				ok(err)
				ok(s.Grant(buyer.ID, 1000, fmt.Sprint("g", n), ""))
				avail := credits.Micro(1000)
				var runs []*run
				check := func(what string) {
					t.Helper()
					held := credits.Micro(0)
					for _, x := range runs {
						if x.open {
							held += x.amount
						}
					}
					b, err := s.CreditSummary(buyer.ID, credits.EarnPolicy{}, time.Now())
					if err != nil || b.Available != avail || b.Held != held {
						t.Fatalf("history %d after %s: %+v %v, want %d available and %d held", n, what, b, err, avail, held)
					}
				}
				for step := range 8 {
					var x *run
					if len(runs) > 0 {
						x = runs[r.IntN(len(runs))]
					}
					switch op := r.IntN(20); {
					case op < 11 || x == nil:
						x = &run{ref: fmt.Sprintf("r:%d:%d", n, step), amount: credits.Micro(1 + r.IntN(100)), old: r.IntN(4) == 0, open: true}
						q := HoldRequest{Ref: x.ref, Buyer: buyer.ID, Model: "m", Source: HoldRelay, Amount: x.amount, FeeBps: 1500, ExpiresAt: time.Now().Add(time.Hour), Seller: seller.ID}
						if r.IntN(4) == 0 {
							x.left, x.amount, x.old = 3, 3*x.amount, true
							q.Source, q.Uses, q.Unit, q.Amount = HoldDirect, 3, q.Amount, x.amount
						}
						if !x.old {
							q.SizeClass = credits.SizeS
						}
						if _, err := s.Reserve(q); errors.Is(err, ErrInsufficient) && x.amount > avail {
							break
						} else if err != nil {
							t.Fatal(err)
						}
						runs, avail = append(runs, x), avail-x.amount
					case op < 19 && x.left > 0: // one use, charged in full
						unit := x.amount / credits.Micro(x.left)
						_, err := s.CaptureUse(x.ref, 4-x.left, unit, true)
						ok(err)
						x.left, x.amount, x.open = x.left-1, x.amount-unit, x.left > 1
						if !x.open {
							x.left = -1
						}
					case op < 19: // the answer came
						price := credits.Micro(1 + r.IntN(max(int(x.amount), 1)))
						if x.old {
							_, err = s.Capture(x.ref, Settlement{Seller: seller.ID, Amount: price})
						} else {
							_, err = s.SettleHold(x.ref, CreditSettlement{Seller: seller.ID, Price: price}, credits.EarnPolicy{}, time.Now())
						}
						if !x.open {
							if !errors.Is(err, ErrNotHeld) {
								t.Fatalf("settled twice: %v", err)
							}
							break
						}
						ok(err)
						x.open, avail, settled = false, avail+x.amount-price, settled+1
					default:
						time.Sleep(2 * time.Millisecond) // the new hub starts after the last run began
						crashes++
						s = crash(t, s, dir, crashes)
						lost := 0
						for _, x := range runs {
							if x.open && x.left == 0 {
								lost, x.open, avail = lost+1, false, avail+x.amount
							}
						}
						start := time.Now()
						if got, err := s.ReleaseLostHolds(start); err != nil || got != lost {
							t.Fatalf("history %d: %d given back (%v), want %d", n, got, err, lost)
						}
						if got, err := s.ReleaseLostHolds(start); err != nil || got != 0 {
							t.Fatalf("history %d: %d given back again (%v)", n, got, err)
						}
						released += lost
						if err := s.CreditCheck(); err != nil {
							t.Fatalf("history %d: %v", n, err)
						}
					}
					check(fmt.Sprint("step ", step))
				}
				if _, err := s.DB().Exec(`UPDATE holds SET expires_at=0 WHERE state='held'`); err != nil { // the next buyer starts with nothing open
					t.Fatal(err)
				}
				_, err = s.ExpireHolds(time.Now(), time.Time{})
				ok(err)
				for _, x := range runs {
					if x.open {
						x.open, avail = false, avail+x.amount
					}
				}
				check("the end")
			}
			ok(s.CreditCheck())
			var double, closed int
			ok(s.DB().QueryRow(`SELECT COUNT(*) FROM (SELECT hold_id FROM ledger_tx WHERE kind IN ('capture','refund') AND ref NOT LIKE 'use:%' GROUP BY hold_id HAVING COUNT(*)>1)`).Scan(&double))
			ok(s.DB().QueryRow(`SELECT COUNT(*) FROM holds WHERE size_class<>''`).Scan(&closed))
			ok(s.DB().QueryRow(`SELECT COUNT(*) FROM events WHERE type IN (?,?)`, credits.EventSettled, credits.EventReleased).Scan(&events))
			if double != 0 || events != closed || crashes == 0 || released == 0 || settled == 0 {
				t.Errorf("%d closed twice, %d events for %d holds; %d crashes, %d released, %d settled", double, events, closed, crashes, released, settled)
			}
			t.Logf("%d crashes, %d amounts given back, %d runs charged", crashes, released, settled)
		})
	}
}
