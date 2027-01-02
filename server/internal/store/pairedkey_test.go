// SPDX-License-Identifier: Apache-2.0

package store

import (
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"
)

// The paired key, its approval row and the pairing's link to it appear together: never a key (or a pairing
// pointing at one) that reads as approved because its row is missing.
func TestCreatePairedNodeKeyWritesApprovalWithKey(t *testing.T) {
	s := open(t)
	p, code, err := s.CreatePairing("pep", "tv", 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimPairing("pep", code); err != nil {
		t.Fatal(err)
	}
	k, secret, err := s.CreatePairedNodeKey("pep", PairedKey{Name: "tv", Status: ApprovalPending, Source: "code", Device: `{"model":"x"}`,
		IP: "10.0.0.2", PairingID: p.ID})
	if err != nil || secret == "" || k.Kind != KindNode {
		t.Fatalf("create: %v %+v", err, k)
	}
	if st, err := s.ApprovalStatus(k.ID); err != nil || st != ApprovalPending {
		t.Fatalf("paired key reads as %q (%v), want pending", st, err)
	}
	got, err := s.PairingByID(p.ID)
	if err != nil || got.KeyID != k.ID || got.NodeName != "tv" || got.Device != `{"model":"x"}` {
		t.Fatalf("pairing not linked: %v %+v", err, got)
	}
	pend, _ := s.PendingApprovals()
	if len(pend) != 1 || pend[0].KeyID != k.ID || pend[0].IP != "10.0.0.2" || pend[0].Source != "code" {
		t.Fatalf("pending: %+v", pend)
	}
}

// A failure anywhere leaves nothing behind: no key, no approval row, no pairing link.
func TestCreatePairedNodeKeyRollsBack(t *testing.T) {
	s := open(t)
	p, code, _ := s.CreatePairing("pep", "tv", 10*time.Minute)
	if _, err := s.ClaimPairing("pep", code); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(`DROP TABLE device_auth`); err != nil { // the last write of the transaction fails
		t.Fatal(err)
	}
	if _, _, err := s.CreatePairedNodeKey("pep", PairedKey{Name: "tv", Status: ApprovalPending, Source: "device", PairingID: p.ID,
		DeviceAuthID: 1}); err == nil {
		t.Fatal("want an error")
	}
	keys, _ := s.ListKeys(true)
	if len(keys) != 0 {
		t.Fatalf("key left behind: %+v", keys)
	}
	if got, _ := s.PairingByID(p.ID); got.KeyID != 0 {
		t.Fatalf("pairing linked to a rolled-back key: %+v", got)
	}
	var n int
	_ = s.DB().QueryRow(`SELECT COUNT(*) FROM node_approvals`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d approval rows left behind", n)
	}
	if _, _, err := s.CreatePairedNodeKey("pep", PairedKey{Name: "tv", Status: "maybe"}); err == nil {
		t.Fatal("unknown status accepted")
	}
}

// Keys without an approval row (made by an admin, or node keys paired before node approval existed) stay
// approved: that is deliberate, and safe only because pairing writes the row with the key.
func TestApprovalStatusWithoutRowIsApproved(t *testing.T) {
	s := open(t)
	k, _, err := s.CreateKey("pep", NewKey{Name: "legacy", Kind: KindNode})
	if err != nil {
		t.Fatal(err)
	}
	if st, err := s.ApprovalStatus(k.ID); err != nil || st != ApprovalApproved {
		t.Fatalf("row-less key: %q %v", st, err)
	}
	if _, _, err := s.CreatePairedNodeKey("pep", PairedKey{Name: "legacy", Status: ApprovalPending, Source: "code"}); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("name clash: %v", err)
	}
}

func TestPairedKeyNodeLimitInTransaction(t *testing.T) {
	s := open(t)
	seven, _ := newAccount(t, s, "seven", "")
	eight, _ := newAccount(t, s, "eight", "")
	nine, _ := newAccount(t, s, "nine", "")
	// the limit is checked inside the insert's transaction, so concurrent redemptions cannot pass it together
	var wg sync.WaitGroup
	var mu sync.Mutex
	made := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _, err := s.CreatePairedNodeKey("pep", PairedKey{Name: "acct.n" + strconv.Itoa(i), Status: ApprovalApproved, Source: "code", Owner: seven.Owner, MaxNodes: 3})
			if err == nil {
				mu.Lock()
				made++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if n, _ := s.ActiveKeyCount(seven.Owner, KindNode); made > 3 || n != made || n == 0 {
		t.Fatalf("made %d keys, %d active; limit 3", made, n)
	}
	// an account's node without a limit given is refused (fails closed); the operator's are not limited
	if _, _, err := s.CreatePairedNodeKey("pep", PairedKey{Name: "acct2.x", Status: ApprovalApproved, Source: "code", Owner: nine.Owner}); !errors.Is(err, ErrNodeLimit) {
		t.Fatalf("no limit given: %v", err)
	}
	if _, _, err := s.CreatePairedNodeKey("pep", PairedKey{Name: "op-tv", Status: ApprovalPending, Source: "code"}); err != nil {
		t.Fatal(err)
	}
	// a device request the account approved but the device has not collected holds a slot
	d, _, _, err := s.CreateDeviceAuth("pep", "pi", "", "203.0.113.1", 15*time.Minute, 5)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveDeviceAuthFor(d.ID, eight.Owner, 1); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.OwnerNodeSlots(eight.Owner); n != 1 {
		t.Fatalf("slots with an approved request: %d", n)
	}
	if _, _, err := s.CreatePairedNodeKey("pep", PairedKey{Name: "acct8.phone", Status: ApprovalApproved, Source: "code", Owner: eight.Owner, MaxNodes: 1}); !errors.Is(err, ErrNodeLimit) {
		t.Fatalf("approved, uncollected request did not hold the slot: %v", err)
	}
	if n, _ := s.ActiveKeyCount(eight.Owner, KindNode); n != 0 {
		t.Fatalf("a refused key was created: %d", n)
	}
}
