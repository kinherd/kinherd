// SPDX-License-Identifier: Apache-2.0

package signing

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
)

func TestCanonical(t *testing.T) {
	cases := []struct{ in, want string }{
		{`{"b":1,"a":[true,false,null],"c":{"z":"x","y":2}}`, `{"a":[true,false,null],"b":1,"c":{"y":2,"z":"x"}}`},
		{"{\n  \"k\" : \"v\" \n}", `{"k":"v"}`},
		{`{"n":[1.0,1.50,-0,0.48145466,1e21,1e-7,123456789012,0.000001]}`, `{"n":[1,1.5,0,0.48145466,1e+21,1e-7,123456789012,0.000001]}`},
		{`{"s":"<40 & \"q\" \\ é   \n\t\u0001"}`, "{\"s\":\"<40 & \\\"q\\\" \\\\ é   \\n\\t\\u0001\"}"},
		{`{"é":1,"z":2,"A":3,"aa":4,"a":5}`, `{"A":3,"a":5,"aa":4,"z":2,"é":1}`},
		// keys sort by UTF-16 code units (RFC 8785 §3.2.3), not UTF-8 bytes: U+1F600 (D83D DE00) before U+FFFF
		{`{"￿":1,"😀":2,"a":3}`, `{"a":3,"😀":2,"￿":1}`},
	}
	for _, c := range cases {
		got, err := CanonicalJSON([]byte(c.in))
		if err != nil {
			t.Fatalf("%s: %v", c.in, err)
		}
		if string(got) != c.want {
			t.Errorf("canonical(%s)\n got %s\nwant %s", c.in, got, c.want)
		}
	}
	if _, err := CanonicalJSON([]byte(`{"a":1} {"b":2}`)); err == nil {
		t.Error("trailing data accepted")
	}
}

func TestKeyIDAndKeyFiles(t *testing.T) {
	pub, priv, _ := GenerateKey()
	sum := sha256.Sum256(pub)
	if KeyID(pub) != hex.EncodeToString(sum[:])[:16] {
		t.Fatal("keyId is not the first 16 hex of sha256(pub)")
	}
	p2, err := ParsePublic("# comment\n" + EncodePublic(pub) + "\n")
	if err != nil || !p2.Equal(pub) {
		t.Fatalf("public round trip: %v", err)
	}
	k2, err := ParsePrivate(EncodePrivate(priv))
	if err != nil || !k2.Equal(priv) {
		t.Fatalf("private round trip: %v", err)
	}
	if _, err := ParsePublic(hex.EncodeToString(pub)); err != nil {
		t.Fatalf("hex public key: %v", err)
	}
	if _, err := ParsePublic("bm90IGEga2V5"); err == nil {
		t.Fatal("short key accepted")
	}
}

func doc(t *testing.T, s string) map[string]any {
	t.Helper()
	v, err := Decode([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return v.(map[string]any)
}

func TestSignVerify(t *testing.T) {
	pub, priv, _ := GenerateKey()
	other, _, _ := GenerateKey()
	kr := NewKeyring(pub)
	d := doc(t, `{"schema":1,"id":"m","sha256":"ab","mean":[0.48145466,0.4578275]}`)
	sig, err := Sign(d, priv)
	if err != nil || sig.KeyID != KeyID(pub) {
		t.Fatalf("sign: %v %+v", err, sig)
	}
	// The signature covers the canonical form: re-encoding with other whitespace / key order still verifies.
	c, _ := Canonical(d)
	re := doc(t, strings.ReplaceAll(string(c), ",", " , "))
	if kid, err := kr.Verify(re); err != nil || kid != sig.KeyID {
		t.Fatalf("verify: %v", err)
	}
	// Re-signing replaces the old signature (the signature field itself is not signed).
	if _, err := Sign(re, priv); err != nil {
		t.Fatal(err)
	}
	if _, err := kr.Verify(re); err != nil {
		t.Fatalf("re-signed: %v", err)
	}

	tampered := doc(t, string(c))
	tampered["sha256"] = "cd"
	if _, err := kr.Verify(tampered); !errors.Is(err, ErrBadSig) {
		t.Fatalf("tampered: %v", err)
	}
	added := doc(t, string(c))
	added["extra"] = true
	if _, err := kr.Verify(added); !errors.Is(err, ErrBadSig) {
		t.Fatalf("added field: %v", err)
	}
	if _, err := NewKeyring(other).Verify(doc(t, string(c))); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("untrusted key: %v", err)
	}
	if _, err := kr.Verify(doc(t, `{"a":1}`)); !errors.Is(err, ErrUnsigned) {
		t.Fatalf("unsigned: %v", err)
	}
	forged := doc(t, string(c))
	forged["signature"].(map[string]any)["sig"] = "AAAA"
	if _, err := kr.Verify(forged); !errors.Is(err, ErrBadSig) {
		t.Fatalf("short sig: %v", err)
	}
	// A signature by another key that claims our keyId fails.
	_, otherPriv, _ := GenerateKey()
	imp := doc(t, `{"a":1}`)
	_, _ = Sign(imp, otherPriv)
	imp["signature"].(map[string]any)["keyId"] = KeyID(pub)
	if _, err := kr.Verify(imp); !errors.Is(err, ErrBadSig) {
		t.Fatalf("impersonation: %v", err)
	}
	var nilRing *Keyring
	if _, err := nilRing.Verify(doc(t, string(c))); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("nil keyring: %v", err)
	}
	_ = ed25519.PublicKeySize
}

func TestNormalizeYAMLValues(t *testing.T) {
	v, err := Normalize(map[string]any{"a": 1, "b": []any{int64(2), 2.5, "x", nil, true}, "c": map[any]any{"k": uint64(3)}})
	if err != nil {
		t.Fatal(err)
	}
	c, _ := Canonical(v)
	if string(c) != `{"a":1,"b":[2,2.5,"x",null,true],"c":{"k":3}}` {
		t.Fatalf("got %s", c)
	}
	if _, err := Normalize(map[any]any{1: "x"}); err == nil {
		t.Fatal("non-string key accepted")
	}
}
