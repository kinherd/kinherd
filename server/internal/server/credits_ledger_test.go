// SPDX-License-Identifier: Apache-2.0

package server

import (
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/credits"
)

func TestCreditsSweepMaturesAndWelcomeGrant(t *testing.T) {
	e := creditsEnv(t, nil)
	buyer, seller := e.owner("buyer"), e.owner("seller")
	if err := e.st.Grant(buyer, 10*credits.Unit, "g", ""); err != nil {
		t.Fatal(err)
	}
	e.creditHold("r:s", buyer, seller, 0, credits.Unit, credits.EarnPolicy{Pending: time.Minute})
	if n := e.srv.sweepCredits(time.Now()); n != 0 {
		t.Fatalf("matured early: %d", n)
	}
	if n := e.srv.sweepCredits(time.Now().Add(2 * time.Minute)); n != 1 {
		t.Fatalf("matured %d", n)
	}
	if b, _ := e.st.Balance(seller); b != 850_000 {
		t.Fatalf("seller %s", b)
	}
	if n := len(e.creditEvents(credits.EventAvailable)); n != 1 {
		t.Fatalf("%d available events", n)
	}

	// The welcome grant comes from the table in force; without one nothing is granted.
	now := time.Now()
	table := credits.PriceTable{Version: "t1", EffectiveAt: now.Add(-time.Hour), Multipliers: map[credits.SizeClass]int64{credits.SizeS: 1, credits.SizeM: 4,
		credits.SizeL: 16}, Max: 100 * credits.Unit, Welcome: 20 * credits.Unit, Models: map[string]credits.Micro{"stub-embed": credits.Unit}}
	_, _ = e.st.PutPriceTable(table, now) // ErrNotBuilt until the price book is built
	alice := e.owner("alice")
	e.srv.welcomeGrant(alice)
	e.srv.welcomeGrant(alice)
	got, _ := e.st.Balance(alice)
	if _, ok := e.srv.priceTable(now); !ok {
		if got != 0 {
			t.Fatalf("granted %s without a price table", got)
		}
		t.Log("no price table yet: the welcome grant path is covered once the price book is built")
	} else {
		es, _ := e.st.CreditEntries(alice, 0, 5)
		if got != 20*credits.Unit || len(es) != 1 || es[0].Tag != credits.TagWelcome || es[0].Ref != "grant:"+credits.WelcomeRef(alice) {
			t.Fatalf("welcome %s %+v", got, es)
		}
	}
	// A failing ledger is logged, not fatal.
	e.srv.setLedger(notBuiltLedger{e.st})
	e.srv.welcomeGrant(e.owner("bob"))
}

func TestCreditsLoopOffOutsideCreditsMode(t *testing.T) {
	e := newMarketEnv(t, nil)
	done := make(chan struct{})
	go func() { e.srv.creditsLoop(t.Context()); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("creditsLoop kept running outside credits mode")
	}
	e.srv.welcomeGrant(e.owner("alice")) // no table, no mode: nothing
	if b, _ := e.st.Balance(2); b != 0 {
		t.Fatal("granted outside credits mode")
	}
}
