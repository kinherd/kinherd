// SPDX-License-Identifier: Apache-2.0

package node

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"kinherd.dev/hub/node-linux/internal/hub"
	"kinherd.dev/hub/node-linux/internal/pkg"
	"kinherd.dev/hub/node-linux/internal/trust"
)

// sharedCases reads the cases the hub, this node and the app share (testdata/protocol) and calls check with each document.
func sharedCases(t *testing.T, file string, check func(doc map[string]any) error) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "protocol", file))
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Base  map[string]any
		Bases map[string]map[string]any
		Cases []struct {
			Name, Base, Linux string
			Set               map[string]any
		}
	}
	if err := json.Unmarshal(raw, &v); err != nil || len(v.Cases) == 0 {
		t.Fatalf("%s: %v", file, err)
	}
	for _, c := range v.Cases {
		base := v.Base
		if c.Base != "" {
			base = v.Bases[c.Base]
		}
		m := maps.Clone(base)
		for k, x := range c.Set {
			if m[k] = x; x == nil {
				delete(m, k)
			}
		}
		b, _ := json.Marshal(m)
		doc, err := trust.ParseObject(b)
		if err != nil {
			t.Fatal(err)
		}
		if err := check(doc); (err == nil) != (c.Linux == "ok") {
			t.Errorf("%s: want %s, got %v", c.Name, c.Linux, err)
		}
	}
}

func TestSharedManifests(t *testing.T) {
	sharedCases(t, "manifests.json", func(doc map[string]any) error {
		_, err := pkg.ParseManifest(doc)
		return err
	})
}

// Through the node's own way in: a recipe it reads is chosen (and here only skipped, because automatic recipes are
// off). The adapter is its own in every case; the hub sends it no other.
func TestSharedRecipes(t *testing.T) {
	n, _, _ := twoKeyNode(t)
	sharedCases(t, "recipes.json", func(doc map[string]any) error {
		doc["node"] = map[string]any{"adapter": "linux"}
		b, _ := json.Marshal(doc)
		frame, _ := json.Marshal(hub.Recipes{Type: hub.TypeRecipes, Recipes: []json.RawMessage{signRecipe(t, seedKey(200), string(b))}})
		n.setRecipeMsg("")
		n.onRecipes(frame, func(any) error { return nil })
		n.mu.Lock()
		defer n.mu.Unlock()
		if n.recipeMsg == "" {
			return errors.New("not chosen")
		}
		return nil
	})
}
