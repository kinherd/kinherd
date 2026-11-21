// SPDX-License-Identifier: Apache-2.0

package trust

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"testing"
)

type sumsVector struct {
	Release string            `json:"release"`
	Sums    string            `json:"sums"`
	Sig     string            `json:"sig"`
	Keys    map[string]string `json:"keys"` // keyId → public key; the vector is signed by both
}

func loadSumsVector(t *testing.T) sumsVector {
	t.Helper()
	b, err := os.ReadFile("testdata/sums-vector.json")
	if err != nil {
		t.Fatal(err)
	}
	var v sumsVector
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Keys) != 2 {
		t.Fatalf("vector has %d keys", len(v.Keys))
	}
	return v
}

// The hub's signer (server/internal/signing) and this verifier agree, and key rotation works: a node trusting
// {dev, prod}, or only one of them, accepts the dual-signed SHA256SUMS; one trusting neither refuses it.
func TestVerifySumsVector(t *testing.T) {
	v := loadSumsVector(t)
	var all []Key
	for id, pub := range v.Keys {
		all = append(all, Key{KeyID: id, PublicKey: pub})
	}
	for _, c := range []struct {
		name string
		keys []Key
		want int
	}{{"both", all, 2}, {"first", all[:1], 1}, {"second", all[1:], 1}} {
		kr, err := NewKeyring(c.keys)
		if err != nil {
			t.Fatal(err)
		}
		kids, err := kr.VerifySums(v.Release, []byte(v.Sums), []byte(v.Sig))
		if err != nil || len(kids) != c.want {
			t.Errorf("%s: %v %v", c.name, kids, err)
		}
	}
	stranger, _ := NewKeyring([]Key{{PublicKey: "w2K7P2iEDPRSk15vmvGaP4vsqtpaXJ/7cWLUjeb/hNI="}})
	if _, err := stranger.VerifySums(v.Release, []byte(v.Sums), []byte(v.Sig)); !errors.Is(err, ErrUnknownKey) {
		t.Errorf("untrusted keys: %v", err)
	}
	kr, _ := NewKeyring(all)
	if _, err := kr.VerifySums(v.Release, []byte(v.Sums+"x"), []byte(v.Sig)); !errors.Is(err, ErrBadSig) {
		t.Errorf("tampered SHA256SUMS: %v", err)
	}
	if _, err := kr.VerifySums("node-v9.9.9", []byte(v.Sums), []byte(v.Sig)); err == nil {
		t.Error("another release accepted")
	}
	relabelled := bytes.Replace([]byte(v.Sig), []byte("release "+v.Release), []byte("release node-v9.9.9"), 1)
	if _, err := kr.VerifySums("node-v9.9.9", []byte(v.Sums), relabelled); !errors.Is(err, ErrBadSig) {
		t.Errorf("relabelled release: %v", err)
	}
	for _, bad := range []string{"", v.Sig[:len(v.Sig)-1], "aigw-sha256sums-v2" + v.Sig[len(SumsHeader):]} {
		if _, err := kr.VerifySums(v.Release, []byte(v.Sums), []byte(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}
