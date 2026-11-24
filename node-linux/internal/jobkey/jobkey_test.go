// SPDX-License-Identifier: Apache-2.0

package jobkey

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"kinherd.dev/hub/node-linux/internal/sealing"
)

func TestStoreLifecycle(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1798761600, 0)
	clock := func() time.Time { return now }
	s, err := open(dir, clock)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(dir, FileName))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("key file mode %v %v", fi.Mode(), err)
	}
	b := s.Bundle()
	if err := b.Validate(now); err != nil {
		t.Fatal(err)
	}
	fp := s.Fingerprint()
	if ReadFingerprint(dir) != fp || fp != b.Fingerprint() {
		t.Fatal("fingerprint")
	}
	// One process at a time.
	if _, err := open(dir, clock); err == nil {
		t.Fatal("a second process opened the keys")
	}
	// The proof of possession verifies against the bundle's device key.
	if err := b.VerifyProof("home-hub", "nonce", s.Proof("home-hub", "nonce", b.KID)); err != nil {
		t.Fatal(err)
	}
	if s.JobPrivate(b.KID) == nil || s.JobPrivate("0000000000000000") != nil {
		t.Fatal("key ring")
	}
	// A week later: rotated, the old key still opens until it expires, the device key stays.
	now = now.Add(RotateEvery + time.Minute)
	if rot, err := s.Rotate(); err != nil || !rot {
		t.Fatalf("rotate %v %v", rot, err)
	}
	nb := s.Bundle()
	if nb.KID == b.KID || nb.Fingerprint() != fp || nb.Validate(now) != nil {
		t.Fatal("rotated bundle")
	}
	if s.JobPrivate(b.KID) == nil || s.JobPrivate(nb.KID) == nil {
		t.Fatal("previous key dropped too early")
	}
	if rot, _ := s.Rotate(); rot {
		t.Fatal("rotated twice")
	}
	// A restart: same device key, a fresh job key, and none of the old process's keys opens any more (its replay
	// cache is gone, so its envelopes must not open again).
	s.Close()
	s2, err := open(dir, clock)
	if err != nil {
		t.Fatal(err)
	}
	b2 := s2.Bundle()
	if s2.Fingerprint() != fp || b2.KID == b.KID || b2.KID == nb.KID || s2.JobPrivate(b.KID) != nil || s2.JobPrivate(nb.KID) != nil {
		t.Fatal("restart kept the old job keys")
	}
	pub, _ := b2.PublicKey()
	env, _, _ := sealing.SealRequest(pub, sealing.Binding{Node: "n", Model: "m"}, "text/plain", []byte("x"), now)
	if _, err := sealing.OpenRequest(s2, sealing.Binding{Node: "n", Model: "m"}, env); err != nil {
		t.Fatal(err)
	}
	s2.Close()
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := open(dir, clock); err == nil {
		t.Fatal("malformed file accepted")
	}
}

// Per-buyer keys: the device key for a buyer survives a restart (what the buyer pins), the job key does not.
func TestStorePerBuyerKeys(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1798761600, 0)
	clock := func() time.Time { return now }
	const buyer = "aaaaaaaaaaaaaaaaaaaaaaaaaa"
	s, err := open(dir, clock)
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.BuyerBundle(buyer)
	if err != nil || a.V != sealing.V2 || a.Validate(now) != nil || a.Fingerprint() == s.Fingerprint() {
		t.Fatalf("per-buyer bundle %+v %v", a, err)
	}
	sig, _ := s.BuyerProof("hub", "nonce", buyer, a.KID)
	if a.VerifyBuyerProof("hub", "nonce", buyer, sig) != nil {
		t.Fatal("per-buyer proof")
	}
	if s.BuyerRing(buyer).JobPrivate(a.KID) == nil || s.BuyerRing("bbbbbbbbbbbbbbbbbbbbbbbbbb").JobPrivate(a.KID) != nil || s.JobPrivate(a.KID) != nil {
		t.Fatal("per-buyer ring")
	}
	s.Close()
	s2, err := open(dir, clock)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	b, _ := s2.BuyerBundle(buyer)
	if b.Fingerprint() != a.Fingerprint() || b.KID == a.KID {
		t.Fatal("after a restart: the per-buyer device key must stay, the job key must change")
	}
}
