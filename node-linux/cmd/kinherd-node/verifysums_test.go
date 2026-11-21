// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"kinherd.dev/hub/node-linux/internal/config"
)

func TestVerifySums(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "internal", "trust", "testdata", "sums-vector.json"))
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Release, Sums, Sig string
		Keys               map[string]string
	}
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	sums, sig := filepath.Join(dir, "SHA256SUMS"), filepath.Join(dir, "SHA256SUMS.sig")
	os.WriteFile(sums, []byte(v.Sums), 0o644)
	os.WriteFile(sig, []byte(v.Sig), 0o644)
	p := config.Paths{Config: filepath.Join(dir, "config"), Data: filepath.Join(dir, "data"), State: filepath.Join(dir, "state")}
	var pubs []string
	for kid, pub := range v.Keys {
		pubs = append(pubs, kid+"="+pub)
	}
	if kids, err := verifySums(p, true, v.Release, pubs[:1], sums, sig); err != nil || len(kids) != 1 {
		t.Fatalf("one trusted key: %v %v", kids, err)
	}
	if kids, err := verifySums(p, true, v.Release, pubs, sums, sig); err != nil || len(kids) != 2 {
		t.Fatalf("both keys: %v %v", kids, err)
	}
	for kid, pub := range v.Keys {
		if _, err := verifySums(p, false, v.Release, []string{pub}, sums, sig); err != nil {
			t.Fatalf("bare base64 key %s: %v", kid, err)
		}
		other := "0000000000000000"
		if kid == other {
			other = "1111111111111111"
		}
		if _, err := verifySums(p, false, v.Release, []string{other + "=" + pub}, sums, sig); err == nil {
			t.Fatal("a key with the wrong keyId accepted")
		}
		break
	}
	if _, err := verifySums(p, true, v.Release, nil, sums, sig); err == nil {
		t.Fatal("verified without any key (not paired)")
	}
	if _, err := verifySums(p, true, v.Release, []string{"w2K7P2iEDPRSk15vmvGaP4vsqtpaXJ/7cWLUjeb/hNI="}, sums, sig); err == nil {
		t.Fatal("verified with an untrusted key")
	}
	if _, err := verifySums(p, true, "node-v9.9.9", pubs, sums, sig); err == nil {
		t.Fatal("verified for another release")
	}
	os.WriteFile(sums, []byte(v.Sums+"x"), 0o644)
	if _, err := verifySums(p, true, v.Release, pubs, sums, sig); err == nil {
		t.Fatal("tampered SHA256SUMS verified")
	}
}
