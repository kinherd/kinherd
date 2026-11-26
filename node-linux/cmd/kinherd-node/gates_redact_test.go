// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"kinherd.dev/hub/node-linux/internal/gates"
)

// The proof record names no home directory: what it takes from the status gets "~"; the engine's output comes
// only after a failed speed gate, at most 8 lines of at most about 200 bytes.
func TestProofFromStatusRedacted(t *testing.T) {
	home := filepath.Join(t.TempDir(), "ann")
	t.Setenv("HOME", home)
	missing := []string{"memory cap: none on macOS",
		"the names (not contents) of the files in " + home + "/src/llama.cpp/build/bin are visible",
		"not a prefix: " + home + "x/bin"}
	var tail []string
	for i := range 12 {
		tail = append(tail, fmt.Sprintf("line %d: loaded %s/models/m.gguf %s", i, home, strings.Repeat("x", 300)))
	}
	called := 0
	tailFn := func() []string { called++; return tail }

	pass := &gates.Record{Gates: []gates.Result{{Gate: "speed", Pass: true}}}
	fromStatus(pass, "sandbox-exec", false, missing, tailFn)
	want := []string{"memory cap: none on macOS", "the names (not contents) of the files in ~/src/llama.cpp/build/bin are visible",
		"not a prefix: " + home + "x/bin"}
	if !slices.Equal(pass.SandboxMissing, want) || pass.EngineTail != nil || called != 0 {
		t.Fatalf("passed: %q %q (tail read %d times)", pass.SandboxMissing, pass.EngineTail, called)
	}
	if !strings.Contains(missing[1], home) {
		t.Fatal("the status strings were changed")
	}

	fail := &gates.Record{Gates: []gates.Result{{Gate: "speed", Pass: false}}}
	fromStatus(fail, "sandbox-exec", false, missing, tailFn)
	if len(fail.EngineTail) != 8 || !strings.HasPrefix(fail.EngineTail[0], "line 4: loaded ~/models/m.gguf") {
		t.Fatalf("tail %q", fail.EngineTail)
	}
	for _, l := range fail.EngineTail {
		if strings.Contains(l, home) || len(l) > 204 {
			t.Fatalf("line %q", l)
		}
	}
	skipped := &gates.Record{Gates: []gates.Result{{Gate: "speed", Skipped: true}}}
	fromStatus(skipped, "", false, nil, tailFn)
	if skipped.EngineTail != nil {
		t.Fatal("tail after a skipped speed gate")
	}
}
