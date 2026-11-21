// SPDX-License-Identifier: Apache-2.0

package store

import (
	"errors"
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
