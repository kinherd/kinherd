// SPDX-License-Identifier: Apache-2.0

package store

import (
	"errors"
	"sync"
	"testing"
	"time"
)

func TestPairingSingleUseAndExpiry(t *testing.T) {
	s := open(t)
	p, code, err := s.CreatePairing("pep", "tv", 15*time.Minute)
	if err != nil || len(code) != 8 || NormCode(code) != code {
		t.Fatalf("create: %v %q", err, code)
	}
	if NormCode(" "+code[:4]+"-"+code[4:]+" ") != code || NormCode("abc") != "" || NormCode("ABCDEFG1") != "" {
		t.Fatal("NormCode")
	}
	if _, err := s.ClaimPairing("other-pepper", code); !errors.Is(err, ErrPairingInvalid) {
		t.Fatalf("wrong pepper: %v", err)
	}
	// Concurrent claims: exactly one wins.
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got, err := s.ClaimPairing("pep", code); err == nil && got.ID == p.ID && got.Name == "tv" {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("%d claims succeeded", wins)
	}
	k, _, err := s.CreatePairedNodeKey("pep", PairedKey{Name: "tv", Status: ApprovalApproved, Source: "code", PairingID: p.ID})
	if err != nil {
		t.Fatal(err)
	}
	_, expired, _ := s.CreatePairing("pep", "", -time.Second)
	if _, err := s.ClaimPairing("pep", expired); !errors.Is(err, ErrPairingInvalid) {
		t.Fatalf("expired: %v", err)
	}
	c, cancelled, _ := s.CreatePairing("pep", "", time.Minute)
	if err := s.CancelPairing(c.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimPairing("pep", cancelled); !errors.Is(err, ErrPairingInvalid) {
		t.Fatalf("cancelled: %v", err)
	}
	ps, _ := s.Pairings()
	if len(ps) != 3 || ps[2].UsedAt == nil || ps[2].NodeName != "tv" || ps[2].KeyID != k.ID {
		t.Fatalf("list: %+v", ps)
	}
}

func TestPairingLimit(t *testing.T) {
	s := open(t)
	for i := 0; i < 50; i++ {
		if _, _, err := s.CreatePairing("pep", "", time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := s.CreatePairing("pep", "", time.Minute); !errors.Is(err, ErrTooManyCodes) {
		t.Fatalf("51st code: %v", err)
	}
}

func TestRecipesAndStatus(t *testing.T) {
	s := open(t)
	r := StoredRecipe{ID: "tv", Version: 1, Title: "TV", Doc: `{"id":"tv"}`, KeyID: "k", Source: "upload"}
	if err := s.AddRecipe(r, false); err != nil {
		t.Fatal(err)
	}
	if err := s.AddRecipe(r, false); !errors.Is(err, ErrRecipeExists) {
		t.Fatalf("duplicate: %v", err)
	}
	if added, err := s.SeedRecipe(StoredRecipe{ID: "seeded", Version: 1, Title: "S", Doc: "{}"}); !added || err != nil {
		t.Fatalf("seed: %v", err)
	}
	if n, _ := s.DeleteRecipe("seeded", 0); n != 1 {
		t.Fatal("delete")
	}
	if added, _ := s.SeedRecipe(StoredRecipe{ID: "seeded", Version: 1, Title: "S", Doc: "{}"}); added {
		t.Fatal("a deleted seed recipe came back")
	}
	dev := &Device{Manufacturer: "TCL", Model: "Smart TV Pro", SoC: "mt5879", OS: "Android 14"}
	for _, st := range []RecipeStatus{{Recipe: "tv", Version: 1, Node: "tv", Device: dev, Status: "failed"},
		{Recipe: "tv", Version: 1, Node: "tv", Device: dev, Status: "applied", Notes: "p50 31 ms"}, // replaces the failure
		{Recipe: "tv", Version: 1, Node: "tv2", Device: dev, Status: "applied"},                    // same device model: counted once
		{Recipe: "tv", Version: 1, Node: "box", Device: &Device{Manufacturer: "X", Model: "Y"}, Status: "failed"},
		{Recipe: "tv", Version: 1, Node: "box2", Device: &Device{Manufacturer: "X", Model: "Z"}, Status: "revoked", Notes: "revoked by list serial 3"}} {
		if err := s.AddRecipeStatus(st); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.AddRecipeStatus(RecipeStatus{Recipe: "tv", Version: 1, Node: "n", Status: "maybe"}); err == nil {
		t.Fatal("bad status accepted")
	}
	stats, _ := s.RecipeStats()
	if c := stats["tv"]; c == nil || c.Applied != 1 || c.Failed != 1 || c.Revoked != 1 || len(c.Devices) != 1 {
		t.Fatalf("stats: %+v", c)
	}
	list, _ := s.RecipeStatuses("tv", 0)
	if len(list) != 4 {
		t.Fatalf("statuses: %+v", list)
	}
}

func TestApprovalStatusFailsClosed(t *testing.T) {
	s := open(t)
	if st, err := s.ApprovalStatus(42); err != nil || st != ApprovalApproved {
		t.Fatalf("no row (admin-made key): %q %v", st, err)
	}
	_ = addApproval(s.db, Approval{KeyID: 7, NodeName: "tv", Status: ApprovalPending, Source: "code"})
	if st, _ := s.ApprovalStatus(7); st != ApprovalPending {
		t.Fatalf("pending: %q", st)
	}
	if _, err := s.DB().Exec(`DROP TABLE node_approvals`); err != nil {
		t.Fatal(err)
	}
	if st, err := s.ApprovalStatus(7); err == nil || st == ApprovalApproved {
		t.Fatalf("database error read as %q, %v", st, err)
	}
}

func TestOwnerPairingIsolationAndLimits(t *testing.T) {
	s := open(t)
	if _, _, err := s.CreateOwnerPairing("pep", "", time.Minute, 0, 3); err == nil {
		t.Fatal("an owned code without an owner")
	}
	a1, codeA, err := s.CreateOwnerPairing("pep", "", 15*time.Minute, 7, 2)
	if err != nil || a1.Owner != 7 {
		t.Fatalf("create: %v %+v", err, a1)
	}
	if _, _, err := s.CreateOwnerPairing("pep", "", 15*time.Minute, 7, 2); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CreateOwnerPairing("pep", "", 15*time.Minute, 7, 2); !errors.Is(err, ErrTooManyCodes) {
		t.Fatalf("third live code of one account: %v", err)
	}
	// another account and the operator have their own limits
	b1, _, err := s.CreateOwnerPairing("pep", "", 15*time.Minute, 8, 2)
	if err != nil {
		t.Fatal(err)
	}
	op, _, err := s.CreatePairing("pep", "tv", 15*time.Minute)
	if err != nil || op.Owner != 0 {
		t.Fatalf("operator code: %v %+v", err, op)
	}
	// each account lists only its own codes
	if l, _ := s.OwnerLivePairings(7); len(l) != 2 || l[0].Owner != 7 || l[1].Owner != 7 {
		t.Fatalf("owner 7 codes: %+v", l)
	}
	if l, _ := s.OwnerLivePairings(8); len(l) != 1 || l[0].ID != b1.ID {
		t.Fatalf("owner 8 codes: %+v", l)
	}
	// nobody cancels another account's code or the operator's
	if err := s.CancelOwnerPairing(8, a1.ID); err == nil {
		t.Fatal("account 8 cancelled account 7's code")
	}
	if err := s.CancelOwnerPairing(7, op.ID); err == nil {
		t.Fatal("an account cancelled the operator's code")
	}
	// the claim carries the owner
	p, err := s.ClaimPairing("pep", codeA)
	if err != nil || p.Owner != 7 || p.ID != a1.ID {
		t.Fatalf("claim: %v %+v", err, p)
	}
	if l, _ := s.OwnerLivePairings(7); len(l) != 1 {
		t.Fatalf("a used code is still listed: %+v", l)
	}
	if err := s.CancelOwnerPairing(8, b1.ID); err != nil {
		t.Fatal(err)
	}
	if l, _ := s.OwnerLivePairings(8); len(l) != 0 {
		t.Fatalf("cancelled code listed: %+v", l)
	}
	if o, _ := s.PairingByID(op.ID); o.Owner != 0 {
		t.Fatalf("operator code owner %d", o.Owner)
	}
}
