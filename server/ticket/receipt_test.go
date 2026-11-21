// SPDX-License-Identifier: Apache-2.0

package ticket

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

// The receipt vector of docs/DIRECT.md: receipt key seed = the bytes 20 21 … 3f, vector 4's jti, seq 1, body "hello".
const (
	receiptSeedHex = "202122232425262728292a2b2c2d2e2f303132333435363738393a3b3c3d3e3f"
	helloSha256    = "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824"
	receiptRpk     = "Kay64UG8yvCyLhqU000LxzYeUm0L/hLIl5S8kyKWbdc="
	receiptVector1 = "1.4VfiqOYEaknkKBZJkN5NcglGT5Of61SVvkbdtSyGXn_zRk0_cJdtCaDrNTDGwg2tDhQdnmV1tECxMuOyBlCzAw"
	vector4        = "eyJ2IjoxLCJraWQiOiI1NjQ3NWFhNzU0NjM0NzRjIiwic3ViIjoiOSIsImNuIjoiYm9iLWFwcCIsIm5vZGUiOiJ0diIsIm1vZGVsIjoiZWZmaWNpZW50bmV0LWxpdGU0IiwidmVyIjoiMiIsImp0aSI6IjAxMjM0NTY3ODlhYmNkZWYwMTIzNDU2Nzg5YWJjZGVmIiwiaWF0IjoxNzk4NzYxNjAwLCJleHAiOjE3OTg3NjE2NjAsInVzZXMiOjEwMCwicHJpY2UiOjEzMiwibGlzdGluZyI6NCwicnBrIjoiS2F5NjRVRzh5dkN5TGhxVTAwMEx4elllVW0wTC9oTElsNVM4a3lLV2JkYz0ifQ.mjSV8vT2A1p8jX6YdfNk2M8iC1pKB2-f-0a_aA09MEapvOBIZVB_fe4jWfIlmF82985hike9-UFmC9PgTRAgDw"
)

var payload4 = Payload{V: 1, Kid: vectorKid, Sub: "9", Cn: "bob-app", Node: "tv", Model: "efficientnet-lite4", Ver: "2",
	Jti: "0123456789abcdef0123456789abcdef", Iat: 1798761600, Exp: 1798761660, Uses: 100, Price: 132, Listing: 4, Rpk: receiptRpk}

func receiptSeed() []byte { b, _ := hex.DecodeString(receiptSeedHex); return b }

func TestReceipt(t *testing.T) {
	seed := receiptSeed()
	pub := base64.StdEncoding.EncodeToString(ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey))
	if pub != receiptRpk {
		t.Fatalf("rpk changed: %s", pub)
	}
	if BodySha256([]byte("hello")) != helloSha256 {
		t.Fatal("sha")
	}
	r := Receipt(seed, payload4.Jti, 1, helloSha256)
	if r != receiptVector1 {
		t.Fatalf("receipt vector changed: %s", r)
	}
	if tok, _ := Sign(vectorKey(t), payload4); tok != vector4 {
		t.Fatalf("vector 4 changed: %s", tok)
	}
	if !VerifyReceipt(receiptRpk, payload4.Jti, 1, helloSha256, r) || !VerifyReceipt(receiptRpk, payload4.Jti, 1, strings.ToUpper(helloSha256), r) {
		t.Fatal("valid receipt refused")
	}
	otherRpk, _, _ := NewReceiptKey()
	for name, bad := range map[string]bool{
		"other seq":  VerifyReceipt(receiptRpk, payload4.Jti, 1, helloSha256, Receipt(seed, payload4.Jti, 2, helloSha256)),
		"seq prefix": VerifyReceipt(receiptRpk, payload4.Jti, 2, helloSha256, r),
		"other jti":  VerifyReceipt(receiptRpk, payload1.Jti, 1, helloSha256, r),
		"other body": VerifyReceipt(receiptRpk, payload4.Jti, 1, BodySha256([]byte("hellp")), r),
		"other key":  VerifyReceipt(otherRpk, payload4.Jti, 1, helloSha256, r),
		"no key":     VerifyReceipt("", payload4.Jti, 1, helloSha256, r),
		"empty":      VerifyReceipt(receiptRpk, payload4.Jti, 1, helloSha256, ""),
		"garbage":    VerifyReceipt(receiptRpk, payload4.Jti, 1, helloSha256, "1.!!!"),
		"short sha":  VerifyReceipt(receiptRpk, payload4.Jti, 1, "abc", r),
		"tampered":   VerifyReceipt(receiptRpk, payload4.Jti, 1, helloSha256, r[:len(r)-2]+"AA"),
	} {
		if bad {
			t.Fatalf("%s accepted", name)
		}
	}
	doc, err := os.ReadFile("../../docs/DIRECT.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{receiptSeedHex, receiptRpk, helloSha256, receiptVector1, vector4} {
		if !strings.Contains(string(doc), s) {
			t.Fatalf("docs/DIRECT.md lacks %s", s)
		}
	}
}

// The node refuses a ticket with rpk without the receipt of its next use, before consuming anything.
func TestVerifierReceipts(t *testing.T) {
	priv, seed := vectorKey(t), receiptSeed()
	now := time.Unix(payload4.Iat+1, 0)
	v := &Verifier{Node: "tv", Keys: map[string]ed25519.PublicKey{vectorKid: priv.Public().(ed25519.PublicKey)}, Now: func() time.Time { return now }}
	p := payload4
	p.Uses = 3
	tok, _ := Sign(priv, p)
	body := BodySha256([]byte("img"))
	rc := func(seq int) string { return Receipt(seed, p.Jti, seq, body) }
	for name, c := range map[string][2]string{"missing": {"", body}, "seq 2 first": {rc(2), body}, "other body": {rc(1), helloSha256}} {
		if _, _, err := v.UseWithReceipt(tok, "efficientnet-lite4", c[0], c[1]); !errors.Is(err, ErrReceipt) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if _, _, err := v.Use(tok, "efficientnet-lite4"); !errors.Is(err, ErrReceipt) {
		t.Fatalf("Use without receipt: %v", err)
	}
	for i := 1; i <= 3; i++ {
		if _, seq, err := v.UseWithReceipt(tok, "efficientnet-lite4", rc(i), body); err != nil || seq != i {
			t.Fatalf("use %d: %d %v", i, seq, err)
		}
	}
	if _, _, err := v.UseWithReceipt(tok, "efficientnet-lite4", rc(4), body); !errors.Is(err, ErrReplay) {
		t.Fatalf("use 4: %v", err)
	}
	// A replayed receipt for an earlier seq is refused.
	p.Jti, p.Uses = NewJTI(), 2
	tok, _ = Sign(priv, p)
	r1 := Receipt(seed, p.Jti, 1, body)
	if _, _, err := v.UseWithReceipt(tok, "efficientnet-lite4", r1, body); err != nil {
		t.Fatal(err)
	}
	if _, _, err := v.UseWithReceipt(tok, "efficientnet-lite4", r1, body); !errors.Is(err, ErrReceipt) {
		t.Fatalf("replayed receipt: %v", err)
	}
}
