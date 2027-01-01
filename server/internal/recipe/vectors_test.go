// SPDX-License-Identifier: Apache-2.0

package recipe

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// The cases the hub, the Linux node and the app share (testdata/protocol/recipes.json).
func TestSharedCases(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "protocol", "recipes.json"))
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Base    map[string]any
		Devices map[string]json.RawMessage
		Cases   []struct {
			Name, Hub string
			Set       map[string]any
		}
		Matches []struct {
			Device, Adapter string
			Match           any
			Hub             int
		}
	}
	if err := json.Unmarshal(raw, &v); err != nil || len(v.Cases) == 0 || len(v.Matches) == 0 {
		t.Fatalf("recipes.json: %v", err)
	}
	with := func(set map[string]any) []byte {
		doc := map[string]any{}
		for _, m := range []map[string]any{v.Base, set} {
			for k, x := range m {
				if doc[k] = x; x == nil {
					delete(doc, k)
				}
			}
		}
		b, _ := json.Marshal(doc)
		return b
	}
	for _, c := range v.Cases {
		r, err := Parse(with(c.Set))
		if err == nil {
			err = r.CheckNew() // as an upload
		}
		if (err == nil) != (c.Hub == "ok") {
			t.Errorf("%s: want %s, got %v", c.Name, c.Hub, err)
		}
	}
	for i, m := range v.Matches {
		r, err := Parse(with(map[string]any{"match": m.Match, "node": map[string]any{"adapter": m.Adapter}}))
		if err != nil {
			t.Fatal(err)
		}
		var d struct {
			Device
			ABI StringList `json:"abi"`
		}
		if err := json.Unmarshal(v.Devices[m.Device], &d); err != nil {
			t.Fatal(err)
		}
		d.Device.ABI = d.ABI
		if got := r.Score(d.Device); got != m.Hub {
			t.Errorf("matches[%d] %s %v: score %d, want %d", i, m.Device, m.Match, got, m.Hub)
		}
	}
}

// A stored recipe with a fraction as a model version still opens; only an upload is refused.
func TestCheckNewIsForUploads(t *testing.T) {
	for doc, ok := range map[string]bool{"1": true, "1.0.0": true, `"1.10"`: true, "1.10": false, "2.0": false, "1e3": false} {
		r, err := Parse([]byte("schema: 1\nid: r\nversion: 1\ntitle: R\nmatch: {model: x}\nnode: {adapter: linux}\nmodels: [{id: m, version: " + doc + "}]\n"))
		if err != nil {
			t.Fatalf("%s: %v", doc, err)
		}
		if err := r.CheckNew(); (err == nil) != ok {
			t.Errorf("version %s: %v", doc, err)
		}
	}
}
