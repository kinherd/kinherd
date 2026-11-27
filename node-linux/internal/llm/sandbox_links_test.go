// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A self-built shared llama.cpp loads its libraries by their versioned links (libllama.1.dylib ->
// libllama.1.1.0.dylib); the sandbox shows those links, and only those that resolve to a pinned file next to them.
func TestPinnedLinks(t *testing.T) {
	d, _ := filepath.EvalSymlinks(tempDir(t))
	other, _ := filepath.EvalSymlinks(tempDir(t))
	real := filepath.Join(d, "libllama-common.1.1.0.dylib")
	writeFile(t, real, "x")
	writeFile(t, filepath.Join(d, "libggml.1.dylib"), "unpinned")
	writeFile(t, filepath.Join(other, "libggml-base.dylib"), "pinned, elsewhere")
	os.Mkdir(filepath.Join(d, "sub"), 0o700)
	if err := os.Symlink(real, filepath.Join(other, "hop")); err != nil { // outside, back to the pinned file
		t.Fatal(err)
	}
	for link, to := range map[string]string{
		"libllama-common.1.dylib": "libllama-common.1.1.0.dylib",              // the loader's name: shown
		"libllama-common.dylib":   "libllama-common.1.dylib",                  // a chain inside the directory: shown
		"libllama-abs.dylib":      real,                                       // absolute, in the directory: shown
		"libggml.dylib":           "libggml.1.dylib",                          // a file that is not pinned
		"libggml-base.1.dylib":    filepath.Join(other, "libggml-base.dylib"), // pinned, but outside
		"libggml-hop.dylib":       filepath.Join(other, "hop"),                // a chain through another directory
		"libggml-up.dylib":        "sub/../libllama-common.1.1.0.dylib",       // a path through a subdirectory
		"libggml-dot.dylib":       d + "/./libllama-common.1.1.0.dylib",       // not a clean path
		"libggml-dir.dylib":       "sub",                                      // a directory
		"libggml-loop.dylib":      "libggml-loop.dylib",                       // a loop
		"libmtmd.1.dylib":         "libmtmd.1.1.0.dylib",                      // dangling
	} {
		if err := os.Symlink(to, filepath.Join(d, link)); err != nil {
			t.Fatal(err)
		}
	}
	entries := map[string]stamp{}
	ents, _ := os.ReadDir(d)
	for _, e := range ents {
		entries[e.Name()] = stamp{}
	}
	ws := []Watch{{Role: "plugins", Path: d, dir: true, entries: entries}, {Role: "plugins", Path: "/nonexistent-kn", dir: true, absent: true}}
	got := pinnedLinks(ws, []string{real, filepath.Join(other, "libggml-base.dylib")})
	want := [][2]string{{filepath.Join(d, "libllama-abs.dylib"), real}, {filepath.Join(d, "libllama-common.1.dylib"), real},
		{filepath.Join(d, "libllama-common.dylib"), real}}
	if !slices.Equal(got, want) {
		t.Errorf("links %v, want %v", got, want)
	}
	// a pinned file in a subdirectory, named through it: not a hop inside the directory
	inSub := filepath.Join(d, "sub", "libsub.dylib")
	writeFile(t, inSub, "x")
	os.Symlink("sub/libsub.dylib", filepath.Join(d, "libsub.dylib"))
	entries["libsub.dylib"] = stamp{}
	if got := pinnedLinks(ws[:1], []string{inSub}); len(got) != 0 {
		t.Errorf("a link through a subdirectory was shown: %v", got)
	}
	// a pinned file named directly (not a link) is not a link
	if _, ok := linkInDir(real, d); ok {
		t.Error("a regular file counted as a link")
	}
	// a link the checked listing does not have is not shown
	if got := pinnedLinks([]Watch{{Role: "plugins", Path: d, dir: true, entries: map[string]stamp{}}}, []string{real}); len(got) != 0 {
		t.Errorf("unlisted links %v", got)
	}
}

func TestReadLinksInSandboxes(t *testing.T) {
	p := testPlan()
	p.ReadFiles = append(p.ReadFiles, "/home/u/l/libllama.1.1.0.so")
	p.ReadLinks = [][2]string{{"/home/u/l/libllama.1.so", "/home/u/l/libllama.1.1.0.so"}}
	prof := sbplProfile(p)
	if !strings.Contains(prof, `(literal "/home/u/l/libllama.1.so")`) {
		t.Errorf("profile has no link:\n%s", prof)
	}
	a := strings.Join(bwrapArgv(p), " ")
	bind, link := strings.Index(a, "--ro-bind /home/u/l/libllama.1.1.0.so /home/u/l/libllama.1.1.0.so"),
		strings.Index(a, "--symlink /home/u/l/libllama.1.1.0.so /home/u/l/libllama.1.so")
	if bind < 0 || link < bind {
		t.Errorf("bwrap: bind %d, link %d: %s", bind, link, a)
	}
	props, _, _ := systemdProps(p, 257)
	if !slices.ContainsFunc(props, func(x string) bool {
		return strings.HasPrefix(x, "BindReadOnlyPaths=") && strings.Contains(x, " /home/u/l/libllama.1.1.0.so:/home/u/l/libllama.1.so")
	}) {
		t.Errorf("systemd: %v", props)
	}

	// Linux: a link inside a system path of Root is bound with it already; under /usr/local (an empty tmpfs) it is
	// made, and counted as bound there
	oldLocal := localDir
	defer func() { localDir = oldLocal }()
	localDir = func() bool { return true }
	p = testPlan()
	p.ReadLinks = [][2]string{{"/usr/lib/x86_64-linux-gnu/libggml.so.0", "/usr/lib/x86_64-linux-gnu/libggml.so.0.9"},
		{"/usr/local/lib/libllama.so.1", "/usr/local/lib/libllama.so.1.1.0"}}
	a = strings.Join(bwrapArgv(p), " ")
	if strings.Contains(a, "libggml.so.0 ") || strings.Contains(a, "--symlink /usr/lib/") ||
		!strings.Contains(a, "--symlink /usr/local/lib/libllama.so.1.1.0 /usr/local/lib/libllama.so.1") {
		t.Errorf("bwrap links: %s", a)
	}
	props, _, _ = systemdProps(p, 257)
	if j := strings.Join(props, "\n"); strings.Contains(j, "libggml.so.0.9:") || !strings.Contains(j, "/usr/local/lib/libllama.so.1.1.0:/usr/local/lib/libllama.so.1") {
		t.Errorf("systemd links: %v", props)
	}
	if b := boundPaths(p); !slices.Contains(b, "/usr/local/lib/libllama.so.1") || slices.Contains(b, "/usr/lib/x86_64-linux-gnu/libggml.so.0") {
		t.Errorf("bound %v", b)
	}
}
