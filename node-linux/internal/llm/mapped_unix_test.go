// SPDX-License-Identifier: Apache-2.0

//go:build linux || darwin

package llm

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// mapFile maps path into this process until the test ends.
func mapFile(t *testing.T, path string) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b, err := syscall.Mmap(int(f.Fd()), 0, 16, syscall.PROT_READ, syscall.MAP_PRIVATE)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Munmap(b) })
}

// The system's real listing of this process: a pinned library passes, also below a directory with a space and
// letters outside ASCII and without a locale (a launchd agent has none); another file at the pinned path and a
// library that is not pinned are refused.
func TestSystemMappedFiles(t *testing.T) {
	for _, k := range []string{"LANG", "LC_ALL", "LC_CTYPE"} {
		t.Setenv(k, "")
	}
	d := filepath.Join(tempDir(t), "José d'Água 日本")
	if err := os.Mkdir(d, 0o700); err != nil {
		t.Fatal(err)
	}
	d, err := filepath.EvalSymlinks(d)
	if err != nil {
		t.Fatal(err)
	}
	lib := writeFile(t, filepath.Join(d, "libllama-é.dylib"), strings.Repeat("x", 64))
	pin := func() []Watch {
		fi, err := os.Stat(lib)
		if err != nil {
			t.Fatal(err)
		}
		st, ok := stampOf(fi)
		return []Watch{{Role: "library " + filepath.Base(lib), Path: lib, st: st, ok: ok}}
	}
	mapFile(t, lib)
	ctx, pid := context.Background(), os.Getpid()
	files, err := systemMappedFiles(ctx, pid)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, f := range files {
		found = found || f.Path == lib && f.HasID && f.Ino == pin()[0].st.Ino
	}
	if !found {
		t.Fatalf("%s not listed with its inode: %+v", lib, files)
	}
	old := mappedFiles
	defer func() { mappedFiles = old }()
	mappedFiles = systemMappedFiles
	if err := checkMapped(ctx, pid, pin()); err != nil {
		t.Fatalf("pinned library: %v", err)
	}
	if err := checkMapped(ctx, pid, nil); !isRefused(err) || !strings.Contains(err.Error(), "not pinned") {
		t.Fatalf("library that is not pinned: %v", err)
	}
	// replaced by a rename: the path is the pinned one, the mapped file is not (Linux says it was deleted)
	if err := os.Rename(writeFile(t, filepath.Join(d, "new"), strings.Repeat("y", 64)), lib); err != nil {
		t.Fatal(err)
	}
	if err := checkMapped(ctx, pid, pin()); !isRefused(err) {
		t.Fatalf("another file at the pinned path: %v", err)
	}
	if _, err := systemMappedFiles(ctx, 1<<30); err == nil {
		t.Fatal("a process that does not exist: an empty list instead of an error")
	}
}

func TestParseLsof(t *testing.T) {
	ms := parseLsof("p42\nftxt\ni1234\nn/opt/my  dir/libggml.dylib\nftxt\nn/no inode\nftxt\nixx\nn/bad inode\nfcwd\ni7\nnpipe\n")
	if len(ms) != 3 || ms[0] != (mapping{Path: "/opt/my  dir/libggml.dylib", Ino: 1234, HasID: true}) ||
		ms[1] != (mapping{Path: "/no inode"}) || ms[2] != (mapping{Path: "/bad inode"}) {
		t.Fatalf("%+v", ms)
	}
	if ms := parseLsof(""); ms != nil {
		t.Fatalf("%+v", ms)
	}
}
