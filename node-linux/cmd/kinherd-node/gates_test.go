// SPDX-License-Identifier: Apache-2.0

package main

import (
	"testing"

	"kinherd.dev/hub/node-linux/internal/llm"
)

func TestParseRecipeRef(t *testing.T) {
	if id, v, err := parseRecipeRef("linux-qwen2.5-1.5b@3"); err != nil || id != "linux-qwen2.5-1.5b" || v != 3 {
		t.Fatal(id, v, err)
	}
	if id, v, err := parseRecipeRef(""); err != nil || id != "" || v != 0 {
		t.Fatal(id, v, err)
	}
	for _, bad := range []string{"x", "x@", "@1", "x@0", "x@one"} {
		if _, _, err := parseRecipeRef(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestPerSlotContext(t *testing.T) {
	for _, c := range []struct {
		cfg  llm.Config
		want int
	}{{llm.Config{}, 4096}, {llm.Config{ContextSize: 8192, Parallel: 2}, 4096}, {llm.Config{ContextSize: 32768}, 32768}} {
		if got := perSlotContext(c.cfg); got != c.want {
			t.Errorf("%+v: %d, want %d", c.cfg, got, c.want)
		}
	}
	if isHex64("ABC") || !isHex64("e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855") {
		t.Fatal("isHex64")
	}
}
