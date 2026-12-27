// SPDX-License-Identifier: Apache-2.0

package signing

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// throwaway keys standing in for the DEV and a future production publisher key
func rotationKeys(t *testing.T) (dev, prod, other ed25519.PrivateKey) {
	t.Helper()
	dev = ed25519.NewKeyFromSeed(bytes.Repeat([]byte{1}, 32))
	prod = ed25519.NewKeyFromSeed(bytes.Repeat([]byte{2}, 32))
	other = ed25519.NewKeyFromSeed(bytes.Repeat([]byte{3}, 32))
	return
}

func pubOf(k ed25519.PrivateKey) ed25519.PublicKey { return k.Public().(ed25519.PublicKey) }

const testSums = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef  aigw-node-linux-amd64\n" // the signed vector in testdata (aigw-node: from before the rename)

func sumsFile(t *testing.T, release string, keys ...ed25519.PrivateKey) []byte {
	t.Helper()
	s := &SumsSignature{Release: release}
	for _, k := range keys {
		sig, err := SignSums(release, []byte(testSums), k)
		if err != nil {
			t.Fatal(err)
		}
		s.Add(sig)
	}
	return s.Marshal()
}

func TestSumsSignatureRoundTrip(t *testing.T) {
	dev, _, _ := rotationKeys(t)
	f := sumsFile(t, "node-v0.2.0", dev, dev) // the same key twice replaces
	if n := strings.Count(string(f), "\nsig "); n != 1 {
		t.Fatalf("%d signature lines:\n%s", n, f)
	}
	s, err := ParseSumsSig(f)
	if err != nil || s.Release != "node-v0.2.0" || len(s.Sigs) != 1 || s.Sigs[0].KeyID != KeyID(pubOf(dev)) {
		t.Fatalf("%+v %v", s, err)
	}
	if !bytes.Equal(s.Marshal(), f) {
		t.Fatal("marshal is not the parsed file")
	}
	if kids, err := NewKeyring(pubOf(dev)).VerifySums("node-v0.2.0", []byte(testSums), f); err != nil || len(kids) != 1 {
		t.Fatal(kids, err)
	}
	if bytes.HasPrefix(SumsMessage("node-v0.2.0", []byte(testSums)), []byte("{")) {
		t.Fatal("the signed message could be mistaken for a JSON document")
	}
}

// A client trusting {dev, prod} accepts a release signed by either (or both) and refuses one signed only by keys
// it does not know; a client that knows only one of them accepts a dual-signed release.
func TestKeyRotationSums(t *testing.T) {
	dev, prod, other := rotationKeys(t)
	both := NewKeyring(pubOf(dev), pubOf(prod))
	for _, c := range []struct {
		name  string
		keys  *Keyring
		sigs  []ed25519.PrivateKey
		want  int
		fails error
	}{
		{"dev only", both, []ed25519.PrivateKey{dev}, 1, nil},
		{"prod only", both, []ed25519.PrivateKey{prod}, 1, nil},
		{"dual", both, []ed25519.PrivateKey{dev, prod}, 2, nil},
		{"unknown", both, []ed25519.PrivateKey{other}, 0, ErrUnknownKey},
		{"old client, dual", NewKeyring(pubOf(dev)), []ed25519.PrivateKey{dev, prod}, 1, nil},
		{"new client, dual", NewKeyring(pubOf(prod)), []ed25519.PrivateKey{prod, dev}, 1, nil},
		{"retired dev", NewKeyring(pubOf(prod)), []ed25519.PrivateKey{dev}, 0, ErrUnknownKey},
		{"no keys", NewKeyring(), []ed25519.PrivateKey{dev}, 0, ErrUnknownKey},
	} {
		kids, err := c.keys.VerifySums("node-v0.2.0", []byte(testSums), sumsFile(t, "node-v0.2.0", c.sigs...))
		if c.fails != nil {
			if !errors.Is(err, c.fails) {
				t.Errorf("%s: %v, want %v", c.name, err, c.fails)
			}
			continue
		}
		if err != nil || len(kids) != c.want {
			t.Errorf("%s: %v %v", c.name, kids, err)
		}
	}
}

// The same keyring accepts manifests (signed JSON) signed by either key and refuses unknown keys.
func TestKeyRotationDocuments(t *testing.T) {
	dev, prod, other := rotationKeys(t)
	both := NewKeyring(pubOf(dev), pubOf(prod))
	for _, c := range []struct {
		key ed25519.PrivateKey
		ok  bool
	}{{dev, true}, {prod, true}, {other, false}} {
		doc := map[string]any{"type": "update", "release": "node-v0.2.0"}
		if _, err := Sign(doc, c.key); err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(doc)
		kid, err := both.VerifyJSON(b)
		if c.ok != (err == nil) {
			t.Errorf("key %s: %v", kid, err)
		}
		if !c.ok && !errors.Is(err, ErrUnknownKey) {
			t.Errorf("key %s: %v, want unknown key", kid, err)
		}
	}
}

func TestSumsTampering(t *testing.T) {
	dev, prod, _ := rotationKeys(t)
	kr := NewKeyring(pubOf(dev), pubOf(prod))
	good := sumsFile(t, "node-v0.2.0", dev)
	if _, err := kr.VerifySums("node-v0.2.0", []byte(testSums+"x"), good); !errors.Is(err, ErrBadSig) {
		t.Errorf("tampered SHA256SUMS: %v", err)
	}
	if _, err := kr.VerifySums("node-v0.1.0", []byte(testSums), good); err == nil {
		t.Error("signature of another release accepted")
	}
	// another release's signature relabelled: the release is signed too
	relabelled := bytes.Replace(sumsFile(t, "node-v0.1.0", dev), []byte("release node-v0.1.0"), []byte("release node-v0.2.0"), 1)
	if _, err := kr.VerifySums("node-v0.2.0", []byte(testSums), relabelled); !errors.Is(err, ErrBadSig) {
		t.Errorf("relabelled signature: %v", err)
	}
	// a good prod signature does not excuse a bad one by a trusted key
	s, _ := ParseSumsSig(sumsFile(t, "node-v0.2.0", prod))
	bad, _ := ParseSumsSig(sumsFile(t, "node-v0.1.0", dev))
	s.Add(bad.Sigs[0])
	if _, err := kr.VerifySums("node-v0.2.0", []byte(testSums), s.Marshal()); !errors.Is(err, ErrBadSig) {
		t.Errorf("bad trusted signature next to a good one: %v", err)
	}
	for _, f := range []string{
		"",
		SumsHeader + "\nrelease node-v0.2.0\n",
		"aigw-sha256sums-v2\nrelease node-v0.2.0\nsig " + strings.Repeat("a", 16) + " " + strings.Repeat("A", 86) + "==\n",
		SumsHeader + "\nrelease ../x\nsig " + strings.Repeat("a", 16) + " " + strings.Repeat("A", 86) + "==\n",
		SumsHeader + "\nrelease node-v0.2.0\nsig " + strings.Repeat("a", 16) + " " + strings.Repeat("A", 86) + "==",
		SumsHeader + "\nrelease node-v0.2.0\nsig " + strings.Repeat("A", 16) + " " + strings.Repeat("A", 86) + "==\n",
		SumsHeader + "\nrelease node-v0.2.0\nsig " + strings.Repeat("a", 16) + "  " + strings.Repeat("A", 86) + "==\n",
		SumsHeader + "\nrelease node-v0.2.0\nsig " + strings.Repeat("a", 16) + " " + strings.Repeat("A", 86) + "==\nsig " + strings.Repeat("a", 16) + " " + strings.Repeat("B", 86) + "==\n",
	} {
		if _, err := ParseSumsSig([]byte(f)); err == nil {
			t.Errorf("parsed %q", f)
		}
	}
}

// The node (a separate module) has its own verifier; this vector, made here, is checked there too
// (node-linux/internal/trust/sums_test.go). AIGW_UPDATE_VECTORS=1 rewrites it.
func TestSumsVector(t *testing.T) {
	dev, prod, _ := rotationKeys(t)
	vec := map[string]any{
		"release": "node-v0.2.0",
		"sums":    testSums,
		"sig":     string(sumsFile(t, "node-v0.2.0", dev, prod)),
		"keys":    map[string]string{KeyID(pubOf(dev)): EncodePublic(pubOf(dev)), KeyID(pubOf(prod)): EncodePublic(pubOf(prod))},
	}
	b, _ := json.MarshalIndent(vec, "", "  ")
	b = append(b, '\n')
	p := filepath.Join("..", "..", "..", "node-linux", "internal", "trust", "testdata", "sums-vector.json")
	if os.Getenv("AIGW_UPDATE_VECTORS") == "1" {
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	have, err := os.ReadFile(p) // node-linux is in this repo: a missing vector fails, it does not skip
	if err != nil || !bytes.Equal(have, b) {
		if err != nil {
			t.Fatalf("%s is missing or unreadable: %v", p, err)
		}
		t.Fatalf("%s is stale (AIGW_UPDATE_VECTORS=1 go test ./internal/signing)", p)
	}
}
