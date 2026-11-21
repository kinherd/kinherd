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

// The test vectors of docs/DIRECT.md.
const (
	vectorSeed = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
	vectorPub  = "A6EHv/POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg="
	vectorKid  = "56475aa75463474c"
	vector1    = "eyJ2IjoxLCJraWQiOiI1NjQ3NWFhNzU0NjM0NzRjIiwic3ViIjoiNyIsImNuIjoicGhvdG8tYXBwIiwibm9kZSI6InBpeGVsLTctcHJvIiwibW9kZWwiOiJjbGlwLWwxNC0zMzYiLCJ2ZXIiOiIxIiwianRpIjoiMDAxMTIyMzM0NDU1NjY3Nzg4OTlhYWJiY2NkZGVlZmYiLCJpYXQiOjE3NjcyMjU2MDAsImV4cCI6MTc2NzIyNTY2MH0.7LjV10njCTTZzWgrbQskA_DOJgjDouwN7tTu2Ge-u7ymjl2VT5YS-6vk-BjQLg985kTwmYlbbsr_2lZpST4iAg"
	vector2    = "eyJ2IjoxLCJraWQiOiI1NjQ3NWFhNzU0NjM0NzRjIiwic3ViIjoiNDIiLCJjbiI6ImhvbWUtYXNzaXN0YW50Iiwibm9kZSI6InR2IiwibW9kZWwiOiJlZmZpY2llbnRuZXQtbGl0ZTQiLCJ2ZXIiOiIyIiwianRpIjoiZmZlZWRkY2NiYmFhOTk4ODc3NjY1NTQ0MzMyMjExMDAiLCJpYXQiOjE3OTg3NjE2MDAsImV4cCI6MTc5ODc2MTY2MH0.GAvha6HZMP8twrsS1DA4gdfIkAr-1aOQcTsWdG19OlSVgogYDa0w2AoZM3oqM9z9IKVWEef7phYmha0q1J2fCA"
	vector3    = "eyJ2IjoxLCJraWQiOiI1NjQ3NWFhNzU0NjM0NzRjIiwic3ViIjoiOSIsImNuIjoiYm9iLWFwcCIsIm5vZGUiOiJ0diIsIm1vZGVsIjoiZWZmaWNpZW50bmV0LWxpdGU0IiwidmVyIjoiMiIsImp0aSI6IjAxMjM0NTY3ODlhYmNkZWYwMTIzNDU2Nzg5YWJjZGVmIiwiaWF0IjoxNzk4NzYxNjAwLCJleHAiOjE3OTg3NjE2NjAsInVzZXMiOjEwMCwicHJpY2UiOjEzMiwibGlzdGluZyI6NH0.-hPzS8ZhkJH_BJQkVzP8juFUwdOR_Fky8mPov3opRwRK50OoFloV8qSWcLl81_D_7pRxCJQ9rHX7KAR9IbW6AQ"
)

var (
	payload1 = Payload{V: 1, Kid: vectorKid, Sub: "7", Cn: "photo-app", Node: "pixel-7-pro", Model: "clip-l14-336", Ver: "1",
		Jti: "00112233445566778899aabbccddeeff", Iat: 1767225600, Exp: 1767225660}
	payload2 = Payload{V: 1, Kid: vectorKid, Sub: "42", Cn: "home-assistant", Node: "tv", Model: "efficientnet-lite4", Ver: "2",
		Jti: "ffeeddccbbaa99887766554433221100", Iat: 1798761600, Exp: 1798761660}
)

func vectorKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	seed, _ := hex.DecodeString(vectorSeed)
	return ed25519.NewKeyFromSeed(seed)
}

func TestVectors(t *testing.T) {
	priv := vectorKey(t)
	pub := priv.Public().(ed25519.PublicKey)
	if got := base64.StdEncoding.EncodeToString(pub); got != vectorPub {
		t.Fatalf("public key %s", got)
	}
	if KeyID(pub) != vectorKid {
		t.Fatalf("kid %s", KeyID(pub))
	}
	keys := map[string]ed25519.PublicKey{vectorKid: pub}
	for i, c := range []struct {
		p   Payload
		tok string
	}{{payload1, vector1}, {payload2, vector2}, {payload3, vector3}} {
		tok, err := Sign(priv, c.p)
		if err != nil || tok != c.tok {
			t.Fatalf("vector %d: %v\n got %s\nwant %s", i+1, err, tok, c.tok)
		}
		got, err := Verify(c.tok, keys, time.Unix(c.p.Iat+10, 0))
		if err != nil || got != c.p {
			t.Fatalf("vector %d verify: %v %+v", i+1, err, got)
		}
	}
	// docs/DIRECT.md carries the same vectors.
	doc, err := os.ReadFile("../../docs/DIRECT.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{vectorSeed, vectorPub, vectorKid, vector1, vector2, vector3, payload3JSON} {
		if !strings.Contains(string(doc), s) {
			t.Fatalf("docs/DIRECT.md lacks %s", s)
		}
	}
}

func TestExpiryAndSkew(t *testing.T) {
	keys := map[string]ed25519.PublicKey{vectorKid: vectorKey(t).Public().(ed25519.PublicKey)}
	for _, c := range []struct {
		at   int64
		want error
	}{
		{payload1.Iat - 31, ErrNotYet}, {payload1.Iat - 30, nil}, {payload1.Exp + 30, nil}, {payload1.Exp + 31, ErrExpired},
	} {
		if _, err := Verify(vector1, keys, time.Unix(c.at, 0)); !errors.Is(err, c.want) {
			t.Fatalf("at %d: %v, want %v", c.at, err, c.want)
		}
	}
}

func TestTamper(t *testing.T) {
	priv := vectorKey(t)
	keys := map[string]ed25519.PublicKey{vectorKid: priv.Public().(ed25519.PublicKey)}
	at := time.Unix(payload1.Iat, 0)
	body, sig, _ := strings.Cut(vector1, ".")
	// Another payload with the original signature.
	p := payload1
	p.Model = "other"
	forged, _ := Sign(priv, p)
	fbody, _, _ := strings.Cut(forged, ".")
	if _, err := Verify(fbody+"."+sig, keys, at); !errors.Is(err, ErrSignature) {
		t.Fatalf("swapped payload: %v", err)
	}
	// A flipped signature bit.
	raw, _ := base64.RawURLEncoding.DecodeString(sig)
	raw[0] ^= 1
	if _, err := Verify(body+"."+base64.RawURLEncoding.EncodeToString(raw), keys, at); !errors.Is(err, ErrSignature) {
		t.Fatalf("flipped sig: %v", err)
	}
	// Another signing key with the same kid.
	other := ed25519.NewKeyFromSeed(make([]byte, 32))
	bad, _ := Sign(other, payload1)
	if _, err := Verify(bad, keys, at); !errors.Is(err, ErrSignature) {
		t.Fatalf("other key: %v", err)
	}
	// Unknown kid.
	if _, err := Verify(vector1, map[string]ed25519.PublicKey{}, at); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("unknown kid: %v", err)
	}
	for _, s := range []string{"", "abc", body, body + "." + sig + ".x", "!!." + sig, body + ".AAAA", strings.Repeat("a", MaxLen+1)} {
		if _, err := Verify(s, keys, at); !errors.Is(err, ErrMalformed) {
			t.Fatalf("%q: %v", trunc(s), err)
		}
	}
}

func trunc(s string) string {
	if len(s) > 20 {
		return s[:20]
	}
	return s
}

func TestVerifierNodeModelReplay(t *testing.T) {
	priv := vectorKey(t)
	now := time.Unix(payload1.Iat+5, 0)
	v := &Verifier{Node: "pixel-7-pro", Keys: map[string]ed25519.PublicKey{vectorKid: priv.Public().(ed25519.PublicKey)}, Now: func() time.Time { return now }}
	if _, err := v.Verify(vector1, "efficientnet-lite4"); !errors.Is(err, ErrWrongModel) {
		t.Fatalf("model: %v", err)
	}
	if _, err := v.Verify(vector1, "clip-l14-336"); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Verify(vector1, "clip-l14-336"); !errors.Is(err, ErrReplay) {
		t.Fatalf("replay: %v", err)
	}
	other := &Verifier{Node: "tv", Keys: v.Keys, Now: v.Now}
	if _, err := other.Verify(vector1, "clip-l14-336"); !errors.Is(err, ErrWrongNode) {
		t.Fatalf("node: %v", err)
	}
	// A fresh ticket verifies; the cache drops expired jtis once it grows.
	p := payload1
	p.Jti = NewJTI()
	tok, _ := Sign(priv, p)
	if _, err := v.Verify(tok, "clip-l14-336"); err != nil {
		t.Fatal(err)
	}
}

// Vector 3 (docs/DIRECT.md): a multi-use, priced ticket.
var payload3 = Payload{V: 1, Kid: vectorKid, Sub: "9", Cn: "bob-app", Node: "tv", Model: "efficientnet-lite4", Ver: "2",
	Jti: "0123456789abcdef0123456789abcdef", Iat: 1798761600, Exp: 1798761660, Uses: 100, Price: 132, Listing: 4}

const payload3JSON = `{"v":1,"kid":"56475aa75463474c","sub":"9","cn":"bob-app","node":"tv","model":"efficientnet-lite4","ver":"2","jti":"0123456789abcdef0123456789abcdef","iat":1798761600,"exp":1798761660,"uses":100,"price":132,"listing":4}`

func TestMultiUse(t *testing.T) {
	priv := vectorKey(t)
	tok, err := Sign(priv, payload3)
	if err != nil {
		t.Fatal(err)
	}
	_, body, _, _ := Parse(tok)
	if string(body) != payload3JSON {
		t.Fatalf("payload bytes %s", body)
	}
	if tok != vector3 {
		t.Fatalf("vector 3 token changed: %s", tok)
	}
	now := time.Unix(payload3.Iat+1, 0)
	v := &Verifier{Node: "tv", Keys: map[string]ed25519.PublicKey{vectorKid: priv.Public().(ed25519.PublicKey)}, Now: func() time.Time { return now }}
	for i := 1; i <= 100; i++ {
		p, seq, err := v.Use(tok, "efficientnet-lite4")
		if err != nil || seq != i || p.AllowedUses() != 100 || p.Price != 132 || p.Listing != 4 {
			t.Fatalf("use %d: seq %d %v", i, seq, err)
		}
	}
	if _, _, err := v.Use(tok, "efficientnet-lite4"); !errors.Is(err, ErrReplay) {
		t.Fatalf("use 101: %v", err)
	}
	// A wrong model does not consume a use.
	p := payload3
	p.Jti, p.Uses = NewJTI(), 2
	tok, _ = Sign(priv, p)
	if _, _, err := v.Use(tok, "clip-l14-336"); !errors.Is(err, ErrWrongModel) {
		t.Fatal(err)
	}
	for i := 1; i <= 2; i++ {
		if _, seq, err := v.Use(tok, "efficientnet-lite4"); err != nil || seq != i {
			t.Fatalf("seq %d %v", seq, err)
		}
	}
	// Absent uses = 1; out-of-range uses are malformed.
	if (Payload{}).AllowedUses() != 1 {
		t.Fatal("default uses")
	}
	p.Jti, p.Uses = NewJTI(), MaxUses+1
	tok, _ = Sign(priv, p)
	if _, _, err := v.Use(tok, "efficientnet-lite4"); !errors.Is(err, ErrMalformed) {
		t.Fatalf("uses > max: %v", err)
	}
}
