// SPDX-License-Identifier: Apache-2.0

package revocation

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/signing"
)

// Throwaway test keys, the same seeds as the trust update tests: A = bytes 1..32, B = bytes 100..131.
func seedKey(start byte) ed25519.PrivateKey {
	s := make([]byte, 32)
	for i := range s {
		s[i] = start + byte(i)
	}
	return ed25519.NewKeyFromSeed(s)
}

var (
	keyA, keyB = seedKey(1), seedKey(100)
	vecNow     = time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	sha1       = strings.Repeat("ab", 32)
)

func pubOf(k ed25519.PrivateKey) ed25519.PublicKey { return k.Public().(ed25519.PublicKey) }

func signed(t *testing.T, doc map[string]any, k ed25519.PrivateKey) map[string]any {
	t.Helper()
	if _, err := Sign(doc, k); err != nil {
		t.Fatal(err)
	}
	b, _ := signing.Canonical(doc)
	out, err := Parse(b) // as a reader gets it
	if err != nil {
		t.Fatalf("parse %s: %v", b, err)
	}
	return out.Doc
}

func vectorLists(t *testing.T) []map[string]any {
	good := signed(t, New(3, vecNow.Add(-time.Hour), vecNow.Add(7*24*time.Hour),
		[]Package{{ID: "clip-l14-336", Version: "1"}, {ID: "efficientnet-lite4-int8", Version: Any}, {ID: "qwen2.5-1.5b-instruct", Version: "2", ManifestSHA256: sha1}},
		[]Recipe{{ID: "google-pixel-7-pro", Version: 2}, {ID: "tcl-smart-tv-pro-mt9689"}}, "Revoked \"clip\" → bad weights\n(test vector) é 😀"), keyA)
	tampered := signed(t, New(4, vecNow.Add(-time.Hour), vecNow.Add(24*time.Hour), []Package{{ID: "clip-l14-336", Version: "1"}}, nil, ""), keyA)
	tampered["serial"] = json.Number("5")
	other := signed(t, New(6, vecNow.Add(-time.Hour), vecNow.Add(24*time.Hour), nil, nil, ""), keyB)
	expired := signed(t, New(7, vecNow.Add(-48*time.Hour), vecNow.Add(-time.Hour), nil, nil, ""), keyA)
	return []map[string]any{good, tampered, other, expired}
}

type vector struct {
	Comment string `json:"comment"`
	Now     string `json:"now"`
	Trusted []struct {
		KeyID     string `json:"keyId"`
		PublicKey string `json:"publicKey"`
	} `json:"trusted"`
	Lists []struct {
		Doc    json.RawMessage `json:"doc"`
		Expect struct {
			OK     bool   `json:"ok"`
			KeyID  string `json:"keyId,omitempty"`
			Serial int64  `json:"serial,omitempty"`
			Error  string `json:"error,omitempty"`
		} `json:"expect"`
	} `json:"lists"`
	Matches []struct {
		Package *Package `json:"package,omitempty"`
		Recipe  *struct {
			ID      string `json:"id"`
			Version int64  `json:"version"`
		} `json:"recipe,omitempty"`
		Revoked bool `json:"revoked"`
	} `json:"matches"`
}

const vectorPath = "testdata/revocations-vector.json"

// TestVector checks the shared vector (also read by node-linux and the app). KINHERD_WRITE_VECTOR=1 writes it.
func TestVector(t *testing.T) {
	lists := vectorLists(t)
	matches := []map[string]any{
		{"package": map[string]any{"id": "clip-l14-336", "version": "1", "manifestSha256": sha1}, "revoked": true},
		{"package": map[string]any{"id": "clip-l14-336", "version": "2"}, "revoked": false},
		{"package": map[string]any{"id": "efficientnet-lite4-int8", "version": "1.0.0"}, "revoked": true},
		{"package": map[string]any{"id": "qwen2.5-1.5b-instruct", "version": "2", "manifestSha256": sha1}, "revoked": true},
		{"package": map[string]any{"id": "qwen2.5-1.5b-instruct", "version": "2", "manifestSha256": strings.Repeat("cd", 32)}, "revoked": false},
		{"package": map[string]any{"id": "qwen2.5-1.5b-instruct", "version": "2"}, "revoked": true},
		{"package": map[string]any{"id": "qwen2.5-1.5b-instruct", "version": "3"}, "revoked": false},
		{"recipe": map[string]any{"id": "google-pixel-7-pro", "version": 2}, "revoked": true},
		{"recipe": map[string]any{"id": "google-pixel-7-pro", "version": 3}, "revoked": false},
		{"recipe": map[string]any{"id": "tcl-smart-tv-pro-mt9689", "version": 9}, "revoked": true},
	}
	want := map[string]any{
		"comment": "Throwaway test keys (seeds 1..32 and 100..131). A node trusting only `trusted` accepts lists[i] when expect.ok; matches are checked against lists[0]. error: badSignature | untrusted | expired.",
		"now":     vecNow.Format(TimeLayout),
		"trusted": []any{map[string]any{"keyId": signing.KeyID(pubOf(keyA)), "publicKey": signing.EncodePublic(pubOf(keyA))}},
		"lists": []any{
			map[string]any{"doc": lists[0], "expect": map[string]any{"ok": true, "keyId": signing.KeyID(pubOf(keyA)), "serial": 3}},
			map[string]any{"doc": lists[1], "expect": map[string]any{"ok": false, "error": "badSignature"}},
			map[string]any{"doc": lists[2], "expect": map[string]any{"ok": false, "error": "untrusted"}},
			map[string]any{"doc": lists[3], "expect": map[string]any{"ok": false, "error": "expired"}},
		},
		"matches": matches,
	}
	b, err := json.MarshalIndent(want, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	b = append(b, '\n')
	if os.Getenv("KINHERD_WRITE_VECTOR") == "1" {
		if err := os.WriteFile(vectorPath, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(vectorPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, b) {
		t.Fatalf("%s is out of date: run KINHERD_WRITE_VECTOR=1 go test ./internal/revocation and copy it to node-linux/internal/trust/testdata and app/src/test/resources", vectorPath)
	}
	var v vector
	if err := json.Unmarshal(got, &v); err != nil {
		t.Fatal(err)
	}
	now, _ := time.Parse(TimeLayout, v.Now)
	keys := signing.NewKeyring()
	for _, k := range v.Trusted {
		pub, _ := signing.ParsePublic(k.PublicKey)
		keys.Add(pub)
	}
	var first *List
	for i, c := range v.Lists {
		l, err := Parse(c.Doc)
		if err != nil {
			t.Fatalf("list %d: %v", i, err)
		}
		kid, err := l.Check(keys, now)
		if c.Expect.OK {
			if err != nil || kid != c.Expect.KeyID || l.Serial != c.Expect.Serial {
				t.Fatalf("list %d: %v %s %d", i, err, kid, l.Serial)
			}
		} else {
			wantErr := map[string]error{"badSignature": signing.ErrBadSig, "untrusted": ErrUntrusted, "expired": ErrExpired}[c.Expect.Error]
			if !errors.Is(err, wantErr) {
				t.Fatalf("list %d: want %s, got %v", i, c.Expect.Error, err)
			}
		}
		if i == 0 {
			first = l
		}
	}
	for i, m := range v.Matches {
		var got bool
		if m.Package != nil {
			got = first.PackageRevoked(m.Package.ID, m.Package.Version, m.Package.ManifestSHA256)
		} else {
			got = first.RecipeRevoked(m.Recipe.ID, m.Recipe.Version)
		}
		if got != m.Revoked {
			t.Fatalf("match %d: got %v", i, got)
		}
	}
}

func TestParseRefuses(t *testing.T) {
	base := func() map[string]any { return New(1, vecNow, vecNow.Add(time.Hour), nil, nil, "") }
	cases := map[string]func(map[string]any){
		"type":      func(d map[string]any) { d["type"] = "trustUpdate" },
		"schema":    func(d map[string]any) { d["schema"] = 2 },
		"serial":    func(d map[string]any) { d["serial"] = 0 },
		"unknown":   func(d map[string]any) { d["extra"] = true },
		"order":     func(d map[string]any) { d["notAfter"] = d["issuedAt"] },
		"too long":  func(d map[string]any) { d["notAfter"] = vecNow.Add(32 * 24 * time.Hour).Format(TimeLayout) },
		"bad time":  func(d map[string]any) { d["issuedAt"] = "2026-11-26 12:00" },
		"pkg id":    func(d map[string]any) { d["packages"] = []any{map[string]any{"id": "../x", "version": "1"}} },
		"pkg field": func(d map[string]any) { d["packages"] = []any{map[string]any{"id": "x", "version": "1", "why": "?"}} },
		"pkg sha": func(d map[string]any) {
			d["packages"] = []any{map[string]any{"id": "x", "version": "1", "manifestSha256": "AB"}}
		},
		"recipe ver":  func(d map[string]any) { d["recipes"] = []any{map[string]any{"id": "x", "version": "2"}} },
		"recipe zero": func(d map[string]any) { d["recipes"] = []any{map[string]any{"id": "x", "version": 0}} },
		"too many": func(d map[string]any) {
			var a []any
			for range MaxEntries + 1 {
				a = append(a, map[string]any{"id": "x", "version": "1"})
			}
			d["packages"] = a
		},
	}
	for name, mod := range cases {
		d := base()
		mod(d)
		b, _ := json.Marshal(d)
		if _, err := Parse(b); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: want ErrInvalid, got %v", name, err)
		}
	}
	if _, err := Parse([]byte(`{"type":"revocations","type":"x"}`)); err == nil {
		t.Fatal("duplicate key accepted")
	}
	if _, err := Parse(bytes.Repeat([]byte(" "), MaxBytes+1)); !errors.Is(err, ErrInvalid) {
		t.Fatal("oversized accepted")
	}
}

func TestCheck(t *testing.T) {
	keys := signing.NewKeyring(pubOf(keyA))
	doc := signed(t, New(2, vecNow.Add(time.Hour), vecNow.Add(2*time.Hour), nil, nil, ""), keyA)
	l, _ := FromDoc(doc)
	if _, err := l.Check(keys, vecNow); !errors.Is(err, ErrNotYet) {
		t.Fatalf("future list: %v", err)
	}
	if _, err := l.Check(keys, vecNow.Add(56*time.Minute)); err != nil { // within the clock skew
		t.Fatalf("skew: %v", err)
	}
	if _, err := l.Check(keys, vecNow.Add(2*time.Hour)); !errors.Is(err, ErrExpired) {
		t.Fatalf("expired: %v", err)
	}
	unsigned, _ := FromDoc(New(2, vecNow, vecNow.Add(time.Hour), nil, nil, ""))
	if _, err := unsigned.Check(keys, vecNow); !errors.Is(err, ErrUntrusted) {
		t.Fatalf("unsigned: %v", err)
	}
	if !(*List)(nil).Expired(vecNow) || (*List)(nil).PackageRevoked("x", "1", "") {
		t.Fatal("nil list")
	}
}

func TestArgs(t *testing.T) {
	p, err := ParsePackageArg("clip@1#" + strings.ToUpper(sha1))
	if err != nil || p.ID != "clip" || p.Version != "1" || p.ManifestSHA256 != sha1 {
		t.Fatalf("%+v %v", p, err)
	}
	if p, _ := ParsePackageArg("clip"); p.Version != Any {
		t.Fatal(p)
	}
	if _, err := ParsePackageArg("clip@1#zz"); err == nil {
		t.Fatal("bad sha accepted")
	}
	r, err := ParseRecipeArg("pixel@3")
	if err != nil || r.Version != 3 {
		t.Fatal(r, err)
	}
	if r, _ := ParseRecipeArg("pixel@*"); r.Version != 0 {
		t.Fatal(r)
	}
	if _, err := ParseRecipeArg("pixel@x"); err == nil {
		t.Fatal("bad version accepted")
	}
}
