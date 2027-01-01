// SPDX-License-Identifier: Apache-2.0

package store

import (
	"fmt"
	"sync"
	"testing"

	"kinherd.dev/hub/server/internal/credits"
)

// Two changes of different fields at the same time are both kept.
func TestConcurrentChangesAreAllKept(t *testing.T) {
	s := open(t)
	o, err := s.CreateOwner("o")
	if err != nil {
		t.Fatal(err)
	}
	newKey := func(i int) int64 {
		k, _, err := s.CreateKey("p", NewKey{Name: fmt.Sprintf("k%d", i), Owner: o.ID, Reach: ReachMarket})
		if err != nil {
			t.Fatal(err)
		}
		return k.ID
	}
	for name, pair := range map[string]func(i int) (a, b func() error, kept func() bool){
		"UpdateKeyMarket": func(i int) (a, b func() error, kept func() bool) {
			id := newKey(i)
			return func() error { _, err := s.UpdateKeyMarket(id, KeyMarket{Reach: ptr(ReachOwn)}); return err },
				func() error { _, err := s.UpdateKeyMarket(id, KeyMarket{Routing: ptr(RoutingCheapest)}); return err },
				func() bool { k, _ := s.KeyByID(id); return k.Reach == ReachOwn && k.Routing == RoutingCheapest }
		},
		"SetKeyLimits": func(i int) (a, b func() error, kept func() bool) {
			id := newKey(1000 + i)
			return func() error { _, err := s.SetKeyLimits(id, KeyLimitsInput{MaxBudget: ptr(credits.Unit)}); return err },
				func() error { _, err := s.SetKeyLimits(id, KeyLimitsInput{TPMLimit: ptr(7)}); return err },
				func() bool { l, _ := s.KeyLimitsOf(id); return l.MaxBudget != nil && l.TPMLimit == 7 }
		},
		"UpdateTeam": func(i int) (a, b func() error, kept func() bool) {
			tm, err := s.CreateTeam(o.ID, TeamInput{Name: ptr(fmt.Sprintf("t%d", i))})
			if err != nil {
				t.Fatal(err)
			}
			return func() error { _, err := s.UpdateTeam(o.ID, tm.ID, TeamInput{MaxBudget: ptr(credits.Unit)}); return err },
				func() error { _, err := s.UpdateTeam(o.ID, tm.ID, TeamInput{TPMLimit: ptr(7)}); return err },
				func() bool { x, _ := s.Team(o.ID, tm.ID); return x.MaxBudget != nil && x.TPMLimit == 7 }
		},
	} {
		lost := 0
		for i := range 50 {
			a, b, kept := pair(i)
			start := make(chan struct{})
			var wg sync.WaitGroup
			for _, f := range []func() error{a, b} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					if err := f(); err != nil {
						t.Error(err)
					}
				}()
			}
			close(start)
			wg.Wait()
			if !kept() {
				lost++
			}
		}
		if lost > 0 {
			t.Errorf("%s: %d of 50 pairs lost a change", name, lost)
		}
	}
}

// A key whose limits cannot be stored is not created at all.
func TestCreateKeyWithItsLimitsOrNotAtAll(t *testing.T) {
	s := open(t)
	if _, err := s.DB().Exec(`CREATE TRIGGER broken BEFORE INSERT ON key_limits BEGIN SELECT RAISE(ABORT, 'broken'); END`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CreateKey("p", NewKey{Name: "app", MaxBudget: ptr(credits.Unit)}); err == nil {
		t.Fatal("created without its cap")
	}
	if ks, err := s.ListKeys(true); err != nil || len(ks) != 0 {
		t.Fatalf("left behind: %+v %v", ks, err)
	}
	if _, _, err := s.CreateKey("p", NewKey{Name: "app"}); err != nil {
		t.Fatalf("a key without limits: %v", err)
	}
}
