// SPDX-License-Identifier: Apache-2.0

package sealing

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"testing"
	"time"
)

const (
	buyerA = "aaaaaaaaaaaaaaaaaaaaaaaaaa"
	buyerB = "bbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func testSecret() []byte { return bytes.Repeat([]byte{0x60}, 32) }

func TestBuyerKeysDistinctAndStable(t *testing.T) {
	start := time.Unix(1798761600, 0)
	now := start.Add(time.Hour)
	clock := func() time.Time { return now }
	k1, err := NewBuyerKeys(testSecret(), start, clock, 0)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := k1.Bundle(buyerA)
	b, _ := k1.Bundle(buyerB)
	if a.V != V2 || b.V != V2 {
		t.Fatalf("versions %d %d, want 2", a.V, b.V)
	}
	for _, k := range []*JobKey{a, b} {
		if err := k.Validate(now); err != nil {
			t.Fatal(err)
		}
	}
	if a.KID == b.KID || a.Pub == b.Pub || a.Fingerprint() == b.Fingerprint() || a.Device.Pub == b.Device.Pub {
		t.Fatal("two buyers share an identifier")
	}
	// The device key is the same for the same secret and buyer (what the buyer pins); the job key is per process.
	k2, _ := NewBuyerKeys(testSecret(), start, clock, 0)
	a2, _ := k2.Bundle(buyerA)
	if a2.Fingerprint() != a.Fingerprint() {
		t.Fatal("the per-buyer device key changed across processes")
	}
	if a2.KID == a.KID {
		t.Fatal("a new process reused a per-buyer job key")
	}
	// Neither equals the plain seed's device key.
	own := SignEd25519(k1.jobKey(buyerA, 0).PublicKey(), ed25519.NewKeyFromSeed(testSecret()), start, start.Add(time.Hour))
	if own.Fingerprint() == a.Fingerprint() {
		t.Fatal("per-buyer device key equals the node's own device key")
	}
	if _, err := k1.Bundle("Not-A-Pseudonym"); !errors.Is(err, ErrBadBuyer) {
		t.Fatalf("malformed buyer: %v", err)
	}
}

func TestBundleV2SignatureIsVersioned(t *testing.T) {
	start := time.Unix(1798761600, 0)
	k, _ := NewBuyerKeys(testSecret(), start, func() time.Time { return start }, 0)
	b, _ := k.Bundle(buyerA)
	c := *b
	c.V = V1
	if c.Validate(start) == nil {
		t.Fatal("a v2 signature verified as v1")
	}
	c.V = 3
	if c.Validate(start) == nil {
		t.Fatal("version 3 accepted")
	}
}

func TestBuyerProof(t *testing.T) {
	start := time.Unix(1798761600, 0)
	k, _ := NewBuyerKeys(testSecret(), start, func() time.Time { return start }, 0)
	b, _ := k.Bundle(buyerA)
	sig, err := k.Proof("hub", "bm9uY2U=", buyerA, b.KID)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.VerifyBuyerProof("hub", "bm9uY2U=", buyerA, sig); err != nil {
		t.Fatal(err)
	}
	for name, err := range map[string]error{
		"other hub":    b.VerifyBuyerProof("other", "bm9uY2U=", buyerA, sig),
		"other nonce":  b.VerifyBuyerProof("hub", "b3RoZXI=", buyerA, sig),
		"other buyer":  b.VerifyBuyerProof("hub", "bm9uY2U=", buyerB, sig),
		"as own proof": b.VerifyProof("hub", "bm9uY2U=", sig),
	} {
		if err == nil {
			t.Errorf("%s: proof accepted", name)
		}
	}
}

func TestBuyerRing(t *testing.T) {
	start := time.Unix(1798761600, 0)
	now := start.Add(time.Minute)
	k, _ := NewBuyerKeys(testSecret(), start, func() time.Time { return now }, 0)
	a0, _ := k.Bundle(buyerA)
	pub, _ := a0.PublicKey()
	env, _, err := SealRequest(pub, Binding{Node: "dev-x", Model: "m"}, "text/plain", []byte("hi"), now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenRequest(k.Ring(buyerA), Binding{Node: "dev-x", Model: "m"}, env); err != nil {
		t.Fatalf("own buyer: %v", err)
	}
	if _, err := OpenRequest(k.Ring(buyerB), Binding{Node: "dev-x", Model: "m"}, env); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("another buyer's ring opened it: %v", err)
	}
	if k.Ring("bad").JobPrivate(a0.KID) != nil {
		t.Fatal("malformed buyer ring opened a key")
	}
	// Next period: a new kid; the previous one still opens for one day, then not.
	origin := start.Add(-BuyerPhase(k.job, buyerA))
	if a0.IAT != origin.Unix() || a0.Exp != a0.IAT+int64(BuyerLifetime/time.Second) {
		t.Fatalf("period 0 bundle %+v (origin %d)", a0, origin.Unix())
	}
	now = origin.Add(BuyerPeriod + time.Hour)
	a1, _ := k.Bundle(buyerA)
	if a1.KID == a0.KID || a1.IAT != origin.Add(BuyerPeriod).Unix() || a1.Exp != a1.IAT+int64(BuyerLifetime/time.Second) {
		t.Fatalf("period 1 bundle %+v", a1)
	}
	if k.Ring(buyerA).JobPrivate(a0.KID) == nil {
		t.Fatal("previous period's key refused within its lifetime")
	}
	now = time.Unix(a0.Exp, 0)
	if k.Ring(buyerA).JobPrivate(a0.KID) != nil {
		t.Fatal("previous period's key opened after it expired")
	}
	if k.Ring(buyerA).JobPrivate(a1.KID) == nil {
		t.Fatal("current key refused")
	}
}

// Each buyer has its own phase: the iat and exp of two buyers' bundles from one process differ, so they cannot link
// the device by its start time; a new process gives a buyer a new phase too.
func TestBuyerPhasesDiffer(t *testing.T) {
	start := time.Unix(1798761600, 0)
	k, _ := NewBuyerKeys(testSecret(), start, func() time.Time { return start }, 0)
	a, _ := k.Bundle(buyerA)
	b, _ := k.Bundle(buyerB)
	if a.IAT == b.IAT || a.Exp == b.Exp {
		t.Fatalf("two buyers share iat/exp: %d/%d %d/%d", a.IAT, a.Exp, b.IAT, b.Exp)
	}
	for _, x := range []*JobKey{a, b} {
		if x.IAT > start.Unix() || x.IAT <= start.Add(-BuyerPeriod).Unix() || x.Validate(start) != nil {
			t.Fatalf("iat %d not within one period before the start %d", x.IAT, start.Unix())
		}
	}
	k2, _ := NewBuyerKeys(testSecret(), start, func() time.Time { return start }, 0)
	if a2, _ := k2.Bundle(buyerA); a2.IAT == a.IAT {
		t.Fatal("a new process kept the buyer's phase") // 1 in 604800 by chance for a fixed start; the job secret is random
	}
}

func TestBuyerCacheBound(t *testing.T) {
	start := time.Unix(1798761600, 0)
	k, _ := NewBuyerKeys(testSecret(), start, func() time.Time { return start }, 2)
	first, _ := k.Bundle(buyerA)
	for _, b := range []string{buyerB, "cccccccccccccccccccccccccc", "dddddddddddddddddddddddddd"} {
		if _, err := k.Bundle(b); err != nil {
			t.Fatal(err)
		}
	}
	if len(k.cache) > 2 {
		t.Fatalf("cache holds %d buyers, max 2", len(k.cache))
	}
	again, _ := k.Bundle(buyerA) // evicted and derived again: the same keys
	if again.KID != first.KID || again.Fingerprint() != first.Fingerprint() {
		t.Fatal("an evicted buyer's keys changed")
	}
}

// Fixed values every implementation reproduces (the Java and Python tests carry the same): a v2 bundle of the
// vectors' job key and device seed, a per-buyer proof, and the two derivations.
func TestPerBuyerVector(t *testing.T) {
	sk, seed := make([]byte, 32), make([]byte, 32)
	for i := range sk {
		sk[i], seed[i] = byte(0x40+i), byte(0x60+i)
	}
	job, _ := ecdh.X25519().NewPrivateKey(sk)
	dev := ed25519.NewKeyFromSeed(seed)
	k := SignEd25519V(V2, job.PublicKey(), dev, time.Unix(1798761600, 0), time.Unix(1799366400, 0))
	if k.Sig != "/dCNwC7IiOVc4C4xeNE+vkDJ7USt3A3nYsAps5h6Z/5qtznwJdcCKfHSbTbPpp97wYbI+YvsFEZRt37xREpRDg==" {
		t.Fatalf("v2 signature %s", k.Sig)
	}
	if err := k.VerifyBuyerProof("home-hub", "bm9uY2U=", buyerA, "74jh1FG1s+OM4AZc64IDZWmCMrajCQpkxcd6Fl8tvNEFxm5fexNqFAuw9o0QHpEy8sF0sZbGk1E4Iyh6HPEbDw=="); err != nil {
		t.Fatal(err)
	}
	if got := hex.EncodeToString(BuyerDeviceSeed(seed, buyerA)); got != "6f7eb76a2e2c3286b5bbebfe32a1bf20cb6bcd44d9cd60aabb6ff53df6e47a03" {
		t.Fatalf("device seed %s", got)
	}
	if got := hex.EncodeToString(BuyerJobSeed(seed, buyerA, 3)); got != "ec327b6d9441be8dc61a60014aff0f9ecfd1dc8261869499eb143901c51ea27a" {
		t.Fatalf("job seed %s", got)
	}
	if a, b := BuyerPhase(seed, buyerA), BuyerPhase(seed, buyerB); a != 466143*time.Second || b != 264021*time.Second {
		t.Fatalf("phases %s %s", a, b)
	}
}
