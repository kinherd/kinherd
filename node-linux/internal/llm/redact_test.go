// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestRedactHome(t *testing.T) {
	home := filepath.Join(t.TempDir(), "ann")
	t.Setenv("HOME", home)
	for in, want := range map[string]string{
		home:                                 "~",
		home + "/a/b":                        "~/a/b",
		"in " + home + " and " + home + "/x": "in ~ and ~/x",
		home + "a/b":                         home + "a/b", // another user's directory
		home + ".old/b":                      home + ".old/b",
		"/elsewhere" + home[0:1]:             "/elsewhere" + home[0:1],
		"no path":                            "no path",
	} {
		if got := RedactHome(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	got := RedactLines([]string{strings.Repeat("é", 150)}, 201) // cut inside a rune: still valid UTF-8
	if len(got) != 1 || len(got[0]) > 204 || !strings.HasSuffix(got[0], "…") || !strings.HasPrefix(got[0], "é") {
		t.Fatalf("%q", got)
	}
}

// status.json's lastOutput is the engine's last lines, home as "~"; the sandbox status keeps its paths.
func TestStatusLastOutput(t *testing.T) {
	home := filepath.Join(t.TempDir(), "ann")
	t.Setenv("HOME", home)
	s := New(Config{ID: "m", Model: "/m.gguf"}, quiet())
	for _, l := range []string{"load " + home + "/m.gguf", "ready"} {
		s.logLine(l)
	}
	s.sbox = &SandboxStatus{Kind: KindSandboxExec, Missing: []string{"the names of the files in " + home + "/bin are visible"}}
	st := s.Status()
	if !slices.Equal(st.LastOutput, []string{"load ~/m.gguf", "ready"}) || !strings.Contains(st.Sandbox.Missing[0], home) {
		t.Fatalf("%q %q", st.LastOutput, st.Sandbox.Missing)
	}
}
