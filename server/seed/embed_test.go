// SPDX-License-Identifier: Apache-2.0

package seed

import (
	"crypto/ed25519"
	"encoding/base64"
	"strings"
	"testing"
)

func TestSeedKeys(t *testing.T) {
	ks := SeedKeys()
	if len(ks) == 0 {
		t.Fatal("no seed keys")
	}
	dev := false
	seen := map[string]bool{}
	for _, k := range ks {
		b, err := base64.StdEncoding.DecodeString(k)
		if err != nil || len(b) != ed25519.PublicKeySize {
			t.Fatalf("seed key %q: not a base64 Ed25519 public key", k)
		}
		if seen[k] {
			t.Fatalf("seed key %q listed twice", k)
		}
		seen[k] = true
		dev = dev || k == strings.TrimSpace(DevPublisherKey)
	}
	if !dev {
		t.Fatal("the DEV publisher key is not among the seed keys")
	}
}
