// SPDX-License-Identifier: Apache-2.0

package store

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/credits"
)

func checkLedger(t *testing.T, s *Store) {
	t.Helper()
	if err := s.LedgerCheck(); err != nil {
		t.Fatal(err)
	}
	if err := s.CreditCheck(); err != nil { // the listing-priced market writes credit entries too
		t.Fatal(err)
	}
}

// A database from before owners: its keys and tickets move to owner #1 "home" on open.
func TestMigrationKeysToHomeOwner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE keys (id INTEGER PRIMARY KEY, name TEXT NOT NULL, kind TEXT NOT NULL CHECK (kind IN ('client','node')), prefix TEXT NOT NULL,
		  hash TEXT NOT NULL UNIQUE, scopes TEXT NOT NULL, rate_per_min INTEGER NOT NULL DEFAULT 0, daily_quota INTEGER NOT NULL DEFAULT 0,
		  enabled INTEGER NOT NULL DEFAULT 1, created_at INTEGER NOT NULL, last_used_at INTEGER, revoked_at INTEGER)`,
		`INSERT INTO keys(name,kind,prefix,hash,scopes,created_at) VALUES('tv','node','sk-aigw-AAAA','h1','["*"]',1),('app','client','sk-aigw-BBBB','h2','["*"]',2)`,
		`CREATE TABLE direct_tickets (jti TEXT PRIMARY KEY, key_id INTEGER NOT NULL, key_name TEXT NOT NULL, node TEXT NOT NULL, model TEXT NOT NULL,
		  version TEXT NOT NULL DEFAULT '', issued_at INTEGER NOT NULL, expires_at INTEGER NOT NULL, reported_at INTEGER)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	s, err := Open(path, "")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	keys, err := s.ListKeys(true)
	if err != nil || len(keys) != 2 {
		t.Fatalf("keys %v %+v", err, keys)
	}
	for _, k := range keys {
		if k.Owner != HomeOwner || k.Routing != RoutingBalanced || k.MaxPrice != nil || k.Reach != ReachOwn { // own nodes only
			t.Fatalf("migrated key %+v", k)
		}
	}
	o, err := s.Owner(HomeOwner)
	if err != nil || o.Name != "home" || o.Keys != 2 || o.Balance != 0 {
		t.Fatalf("home owner %+v %v", o, err)
	}
	if err := s.RecordTickets([]IssuedTicket{{Jti: "j", KeyID: 2, KeyName: "app", Node: "tv", Model: "m", IssuedAt: time.Now(), ExpiresAt: time.Now(),
		Price: 5, Listing: 9}}); err != nil {
		t.Fatal(err)
	}
	if tk, err := s.ClaimUse("j", "tv", "m", 1, time.Now()); err != nil || tk.Price != 5 || tk.Listing != 9 {
		t.Fatalf("ticket %+v %v", tk, err)
	}
	// Opening again is a no-op.
	s.Close()
	if s, err = Open(path, ""); err != nil {
		t.Fatal(err)
	}
	checkLedger(t, s)
}

// A new owner has no wallet row: it reads as 0 everywhere, and the first credits create it.
func TestWalletAppearsWithTheFirstCredits(t *testing.T) {
	s := open(t)
	o, err := s.CreateOwner("bob")
	if err != nil {
		t.Fatal(err)
	}
	wallets := func() (n int) {
		if err := s.DB().QueryRow(`SELECT COUNT(*) FROM ledger_accounts WHERE kind='wallet' AND owner_id=?`, o.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if b, err := s.Balance(o.ID); wallets() != 0 || b != 0 || err != nil || o.Balance != 0 {
		t.Fatalf("%d wallets, balance %s %v", wallets(), b, err)
	}
	if _, err := s.Reserve(hold("h0", o.ID, 1)); !errors.Is(err, ErrInsufficient) {
		t.Fatalf("reserve without credits: %v", err)
	}
	if err := s.Grant(o.ID, 10, "g", ""); err != nil {
		t.Fatal(err)
	}
	if b, _ := s.Balance(o.ID); wallets() != 1 || b != 10 {
		t.Fatalf("%d wallets, balance %s", wallets(), b)
	}
	if err := s.CreditCheck(); err != nil {
		t.Fatal(err)
	}
}

func TestOwnersKeysAndListings(t *testing.T) {
	s := open(t)
	bob, err := s.CreateOwner("bob")
	if err != nil || bob.ID != 2 {
		t.Fatalf("%+v %v", bob, err)
	}
	if _, err := s.CreateOwner("bob"); !errors.Is(err, ErrOwnerExists) {
		t.Fatalf("dup owner: %v", err)
	}
	max := credits.Micro(500)
	k, _, err := s.CreateKey("pep", NewKey{Name: "bob-app", Owner: bob.ID, Routing: RoutingCheapest, MaxPrice: &max})
	if err != nil || k.Owner != bob.ID || k.Routing != RoutingCheapest || *k.MaxPrice != 500 {
		t.Fatalf("%+v %v", k, err)
	}
	if _, _, err := s.CreateKey("pep", NewKey{Name: "x", Owner: 99}); err == nil {
		t.Fatal("unknown owner accepted")
	}
	if _, _, err := s.CreateKey("pep", NewKey{Name: "y", Routing: "random"}); err == nil {
		t.Fatal("bad routing accepted")
	}
	fast := RoutingFastest
	if k, err = s.UpdateKeyMarket(k.ID, KeyMarket{Routing: &fast, ClearMaxPrice: true}); err != nil || k.Routing != fast || k.MaxPrice != nil {
		t.Fatalf("update %+v %v", k, err)
	}
	if o, _ := s.KeyOwner(k.ID); o != bob.ID {
		t.Fatalf("owner of key %d", o)
	}
	l, err := s.UpsertListing(Listing{Owner: bob.ID, Node: "tv", Model: "m", Price: 100, Enabled: true, Visibility: VisibilityMarket})
	if err != nil || l.ID == 0 || l.Price != 100 {
		t.Fatalf("%+v %v", l, err)
	}
	l2, err := s.UpsertListing(Listing{Owner: bob.ID, Node: "tv", Model: "m", Price: 250, PerSecond: 3, Visibility: VisibilityPrivate})
	if err != nil || l2.ID != l.ID || l2.Price != 250 || l2.PerSecond != 3 || l2.Enabled || l2.Visibility != VisibilityPrivate {
		t.Fatalf("%+v %v", l2, err)
	}
	if _, err := s.UpsertListing(Listing{Owner: bob.ID, Node: "tv", Model: "m", Visibility: "public"}); err == nil {
		t.Fatal("bad visibility accepted")
	}
	if ls, _ := s.ListingsForModel("m"); len(ls) != 1 {
		t.Fatalf("%+v", ls)
	}
	if ls, _ := s.MarketListings(); len(ls) != 0 {
		t.Fatalf("market %+v", ls)
	}
}

func hold(ref string, buyer int64, amount credits.Micro) HoldRequest {
	return HoldRequest{Ref: ref, Buyer: buyer, KeyID: 7, KeyName: "app", Model: "m", Source: HoldRelay, Amount: amount, FeeBps: 1500,
		ExpiresAt: time.Now().Add(time.Hour)}
}

func TestLedgerReserveCaptureRefund(t *testing.T) {
	s := open(t)
	bob, _ := s.CreateOwner("bob")
	if err := s.Grant(bob.ID, 10_000, "g1", "top-up"); err != nil {
		t.Fatal(err)
	}
	if err := s.Grant(bob.ID, 10_000, "g1", "top-up"); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("duplicate grant: %v", err)
	}
	if err := s.Grant(bob.ID, 0, "g0", ""); err == nil {
		t.Fatal("zero grant accepted")
	}
	// Reserve 4000, capture 3000 for home's node: fee 450 → platform, 2550 → home, 1000 back to bob.
	if _, err := s.Reserve(hold("r1", bob.ID, 4000)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Reserve(hold("r1", bob.ID, 4000)); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("duplicate reserve: %v", err)
	}
	if o, _ := s.Owner(bob.ID); o.Balance != 6000 || o.Held != 4000 {
		t.Fatalf("after reserve %+v", o)
	}
	checkLedger(t, s)
	h, err := s.Capture("r1", Settlement{Seller: HomeOwner, Node: "tv", Listing: 1, Amount: 3000})
	if err != nil || h.State != HoldCaptured || h.Captured != 3000 || h.Fee != 450 || h.Node != "tv" {
		t.Fatalf("capture %+v %v", h, err)
	}
	// Capturing again never charges twice; refunding a captured hold does nothing.
	if _, err := s.Capture("r1", Settlement{Seller: HomeOwner, Amount: 3000}); !errors.Is(err, ErrNotHeld) {
		t.Fatalf("second capture: %v", err)
	}
	if _, err := s.Refund("r1", ""); !errors.Is(err, ErrNotHeld) {
		t.Fatalf("refund after capture: %v", err)
	}
	bal := func(o int64) credits.Micro { b, _ := s.Balance(o); return b }
	if bal(bob.ID) != 7000 || bal(HomeOwner) != 2550 {
		t.Fatalf("balances bob %d home %d", bal(bob.ID), bal(HomeOwner))
	}
	if p, _ := s.PlatformBalance(); p != 450 {
		t.Fatalf("platform %d", p)
	}
	// Capture is capped at the reservation.
	_, _ = s.Reserve(hold("r2", bob.ID, 1000))
	if h, _ := s.Capture("r2", Settlement{Seller: HomeOwner, Node: "tv", Amount: 999999}); h.Captured != 1000 {
		t.Fatalf("cap %+v", h)
	}
	// Refund returns everything; a seller equal to the buyer is a refund.
	_, _ = s.Reserve(hold("r3", bob.ID, 2000))
	if h, err := s.Refund("r3", "node failed"); err != nil || h.State != HoldRefunded {
		t.Fatalf("refund %+v %v", h, err)
	}
	_, _ = s.Reserve(hold("r4", bob.ID, 2000))
	if h, _ := s.Capture("r4", Settlement{Seller: bob.ID, Amount: 2000}); h.State != HoldRefunded || h.Captured != 0 {
		t.Fatalf("self capture %+v", h)
	}
	if bal(bob.ID) != 6000 {
		t.Fatalf("bob %d", bal(bob.ID))
	}
	// Insufficient balance.
	if _, err := s.Reserve(hold("r5", bob.ID, 6001)); !errors.Is(err, ErrInsufficient) {
		t.Fatalf("overdraw: %v", err)
	}
	if _, err := s.HoldByRef("r5"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("failed reservation left a hold: %v", err)
	}
	// Expired holds are refunded.
	r := hold("r6", bob.ID, 500)
	r.ExpiresAt = time.Now().Add(-time.Second)
	_, _ = s.Reserve(r)
	if n, err := s.ExpireHolds(time.Now(), time.Time{}); err != nil || n != 1 {
		t.Fatalf("expire %d %v", n, err)
	}
	if bal(bob.ID) != 6000 {
		t.Fatalf("bob after expiry %d", bal(bob.ID))
	}
	hist, _ := s.WalletHistory(bob.ID, 100)
	if len(hist) != 10 || hist[len(hist)-1].Kind != "grant" || hist[len(hist)-1].Amount != 10_000 {
		t.Fatalf("history %d %+v", len(hist), hist)
	}
	earn, _ := s.Earnings(HomeOwner, time.Now().Add(-time.Hour))
	if len(earn) != 1 || earn[0].Requests != 2 || earn[0].Gross != 4000 || earn[0].Fee != 600 || earn[0].Net != 3400 {
		t.Fatalf("earnings %+v", earn)
	}
	spend, _ := s.Spend(bob.ID, time.Now().Add(-time.Hour))
	if len(spend) != 1 || spend[0].Spent != 4000 || spend[0].Requests != 2 {
		t.Fatalf("spend %+v", spend)
	}
	checkLedger(t, s)
}

// Concurrent reservations never overdraw: with 100 credits-worth of balance and 50 goroutines each reserving 7,
// exactly 14 succeed.
func TestLedgerConcurrentReservations(t *testing.T) {
	s := open(t)
	bob, _ := s.CreateOwner("bob")
	_ = s.Grant(bob.ID, 100, "g", "")
	var ok, short atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := s.Reserve(hold(fmt.Sprintf("c%d", i), bob.ID, 7))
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
	if ok.Load() != 14 || short.Load() != 36 {
		t.Fatalf("ok %d short %d", ok.Load(), short.Load())
	}
	if b, _ := s.Balance(bob.ID); b != 2 {
		t.Fatalf("balance %d", b)
	}
	// Concurrent captures and refunds of the same holds settle each exactly once.
	var settled atomic.Int64
	for i := 0; i < 50; i++ {
		for _, capture := range []bool{true, false} {
			wg.Add(1)
			go func(i int, capture bool) {
				defer wg.Done()
				var err error
				if capture {
					_, err = s.Capture(fmt.Sprintf("c%d", i), Settlement{Seller: HomeOwner, Amount: 7})
				} else {
					_, err = s.Refund(fmt.Sprintf("c%d", i), "")
				}
				if err == nil {
					settled.Add(1)
				}
			}(i, capture)
		}
	}
	wg.Wait()
	if settled.Load() != 14 {
		t.Fatalf("settled %d times", settled.Load())
	}
	checkLedger(t, s)
}

// A multi-use hold settles per use: charged, failed and unverified uses; it closes and refunds the rest when every
// use was reported.
func TestLedgerCaptureUse(t *testing.T) {
	s := open(t)
	bob, _ := s.CreateOwner("bob")
	_ = s.Grant(bob.ID, 1000, "g", "")
	r := hold("t:j", bob.ID, 400)
	r.Source, r.Uses, r.Unit, r.Seller, r.Node = HoldDirect, 4, 100, HomeOwner, "tv"
	if _, err := s.Reserve(r); err != nil {
		t.Fatal(err)
	}
	if h, err := s.CaptureUse("t:j", 1, 150, true); err != nil || h.Captured != 100 || h.ChargedUses != 1 { // capped at the unit
		t.Fatalf("use 1 %+v %v", h, err)
	}
	if _, err := s.CaptureUse("t:j", 1, 100, true); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("use 1 again: %v", err)
	}
	if _, err := s.CaptureUse("t:j", 5, 100, true); err == nil {
		t.Fatal("use beyond uses accepted")
	}
	_, _ = s.CaptureUse("t:j", 2, 0, true)    // failed
	_, _ = s.CaptureUse("t:j", 3, 100, false) // no valid receipt
	h, err := s.CaptureUse("t:j", 4, 100, true)
	if err != nil || h.State != HoldCaptured || h.Captured != 200 || h.Unverified != 1 || h.Consumed != 4 || h.Remaining() != 200 {
		t.Fatalf("closed %+v %v", h, err)
	}
	if b, _ := s.Balance(bob.ID); b != 800 {
		t.Fatalf("bob %d", b)
	}
	if e, _ := s.Earnings(HomeOwner, time.Now().Add(-time.Hour)); len(e) != 1 || e[0].Requests != 2 || e[0].Unverified != 1 || e[0].Net != 170 {
		t.Fatalf("earnings %+v", e)
	}
	checkLedger(t, s)
}

// A direct hold's unused rest goes back at expiry; uses reported later are counted and charged afresh from the
// wallet when verified and covered, else recorded unpaid. Old holds with a long expiry are swept by creation time.
func TestLedgerLateUse(t *testing.T) {
	s := open(t)
	bob, _ := s.CreateOwner("bob")
	_ = s.Grant(bob.ID, 500, "g", "")
	r := hold("t:late", bob.ID, 400)
	r.Source, r.Uses, r.Unit, r.Seller, r.Node, r.ExpiresAt = HoldDirect, 4, 100, HomeOwner, "tv", time.Now().Add(2*time.Minute)
	if _, err := s.Reserve(r); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CaptureUse("t:late", 1, 100, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CaptureLateUse("t:late", 2, 100, true); err == nil {
		t.Fatal("late use on an open hold")
	}
	if n, _ := s.ExpireHolds(time.Now().Add(time.Minute), time.Time{}); n != 0 {
		t.Fatalf("expired early: %d", n)
	}
	if n, _ := s.ExpireHolds(time.Now().Add(3*time.Minute), time.Time{}); n != 1 {
		t.Fatalf("expire: %d", n)
	}
	if b, _ := s.Balance(bob.ID); b != 400 { // 500 − the one use charged
		t.Fatalf("bob after expiry %d", b)
	}
	// Late: use 2 verified → charged from the wallet; again → duplicate; use 3 unverified → counted, unpaid.
	if c, err := s.CaptureLateUse("t:late", 2, 150, true); err != nil || c != 100 {
		t.Fatalf("late use 2: %d %v", c, err)
	}
	if _, err := s.CaptureLateUse("t:late", 2, 100, true); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("late use 2 again: %v", err)
	}
	if _, err := s.CaptureUse("t:late", 3, 100, true); !errors.Is(err, ErrNotHeld) {
		t.Fatalf("capture on a closed hold: %v", err)
	}
	if c, err := s.CaptureLateUse("t:late", 3, 100, false); err != nil || c != 0 {
		t.Fatalf("late unverified: %d %v", c, err)
	}
	if _, err := s.CaptureLateUse("t:late", 5, 100, true); err == nil {
		t.Fatal("late use beyond uses accepted")
	}
	// The wallet cannot cover use 4: recorded, not charged.
	_ = s.Grant(bob.ID, 1, "g2", "")
	r2 := hold("drain", bob.ID, 301)
	if _, err := s.Reserve(r2); err != nil {
		t.Fatal(err)
	}
	if c, err := s.CaptureLateUse("t:late", 4, 100, true); !errors.Is(err, ErrInsufficient) || c != 0 {
		t.Fatalf("late use without balance: %d %v", c, err)
	}
	h, _ := s.HoldByRef("t:late")
	if h.State != HoldCaptured || h.Captured != 200 || h.ChargedUses != 2 || h.Consumed != 4 || h.Unverified != 1 {
		t.Fatalf("hold %+v", h)
	}
	if b, _ := s.Balance(HomeOwner); b != 170 {
		t.Fatalf("seller %d", b)
	}
	checkLedger(t, s)
	// A hold reserved with a long expiry (an older grace) is swept once it is older than the cutoff.
	_ = s.Grant(bob.ID, 100, "g3", "")
	r3 := hold("t:old", bob.ID, 100)
	r3.Source, r3.Seller, r3.ExpiresAt = HoldDirect, HomeOwner, time.Now().Add(48*time.Hour)
	if _, err := s.Reserve(r3); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.ExpireHolds(time.Now(), time.Now().Add(-time.Minute)); n != 0 {
		t.Fatalf("young hold swept: %d", n)
	}
	if n, _ := s.ExpireHolds(time.Now(), time.Now().Add(time.Second)); n != 1 {
		t.Fatalf("old hold not swept: %d", n)
	}
	checkLedger(t, s)
}
