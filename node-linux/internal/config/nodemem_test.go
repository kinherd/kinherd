// SPDX-License-Identifier: Apache-2.0

package config

import (
	"os"
	"path/filepath"
	"testing"
)

// The node's own memory cap: nodeMemoryMaxMB when set; else max(512, memoryLimitMB + 256) when models run inside
// the node, else 512.
func TestNodeMemoryMB(t *testing.T) {
	for _, c := range []struct {
		set    Settings
		inNode bool
		want   int
	}{
		{Settings{MemoryLimitMB: 1024}, true, 1280},
		{Settings{MemoryLimitMB: 1024}, false, 512},
		{Settings{MemoryLimitMB: 100}, true, 512},
		{Settings{MemoryLimitMB: 1024, NodeMemoryMaxMB: 700}, true, 700},
		{Settings{NodeMemoryMaxMB: 2048}, false, 2048},
		{Defaults(), true, 1280},
	} {
		if got := c.set.NodeMemoryMB(c.inNode); got != c.want {
			t.Errorf("%+v inNode %v: %d, want %d", c.set.MemoryLimitMB, c.inNode, got, c.want)
		}
	}
	p := Paths{Data: t.TempDir()}
	if p.ModelsInNode() {
		t.Error("no models directory: models in the node")
	}
	if err := os.MkdirAll(filepath.Join(p.Models(), "pkg"), 0o700); err != nil {
		t.Fatal(err)
	}
	if !p.ModelsInNode() {
		t.Error("a package installed: no models in the node")
	}
}
