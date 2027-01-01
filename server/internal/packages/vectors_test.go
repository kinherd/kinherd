// SPDX-License-Identifier: Apache-2.0

package packages

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"kinherd.dev/hub/server/internal/signing"
)

// The cases the hub, the Linux node and the app share (testdata/protocol/manifests.json).
func TestSharedCases(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "protocol", "manifests.json"))
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Bases map[string]map[string]any
		Cases []struct {
			Name, Base, Hub, Linux, Android, Why string
			Set                                  map[string]any
		}
	}
	if err := json.Unmarshal(raw, &v); err != nil || len(v.Cases) == 0 {
		t.Fatalf("manifests.json: %v", err)
	}
	pub, priv, _ := signing.GenerateKey()
	for _, c := range v.Cases {
		m := maps.Clone(v.Bases[c.Base])
		for k, x := range c.Set {
			if m[k] = x; x == nil {
				delete(m, k)
			}
		}
		doc, err := signing.Normalize(m)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := signing.Sign(doc.(map[string]any), priv); err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(doc)
		_, _, err = Verify(signing.NewKeyring(pub), b)
		if err == nil {
			err = checkNew(b)
		}
		if (err == nil) != (c.Hub == "ok") {
			t.Errorf("%s: want %s, got %v", c.Name, c.Hub, err)
		}
		if c.Hub == "ok" && c.Linux != "ok" && c.Android != "ok" && c.Why == "" {
			t.Errorf("%s: the hub takes a package no node does", c.Name)
		}
	}
}
