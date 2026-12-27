// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"testing"
)

// After a self-update the updater keeps <exe>.prev (and may leave <exe>.new); the installer puts the TFLite
// library in ~/.local/lib/aigw-node. Uninstall removes all of them, and nothing else in ~/.local.
func TestRemoveBinaryLeavesNoUpdaterFiles(t *testing.T) {
	home := t.TempDir()
	bin := filepath.Join(home, ".local", "bin")
	lib := filepath.Join(home, ".local", "lib", "aigw-node")
	other := filepath.Join(home, ".local", "lib", "other", "keep")
	for _, d := range []string{bin, lib, filepath.Dir(other)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	exe := filepath.Join(bin, "kinherd-node")
	for _, f := range []string{exe, exe + ".prev", exe + ".new", filepath.Join(lib, "libtensorflowlite_c.so"), filepath.Join(lib, "libtensorflowlite_c.so.prev"), other, filepath.Join(bin, "unrelated")} {
		if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(exe, filepath.Join(bin, "aigw-node")); err != nil {
		t.Fatal(err)
	}
	removeBinary(exe, home)
	for _, gone := range []string{exe, exe + ".prev", exe + ".new", filepath.Join(bin, "aigw-node"), lib} {
		if _, err := os.Lstat(gone); !os.IsNotExist(err) {
			t.Errorf("%s still there after uninstall (err %v)", gone, err)
		}
	}
	for _, kept := range []string{other, filepath.Join(bin, "unrelated")} {
		if _, err := os.Stat(kept); err != nil {
			t.Errorf("%s removed: %v", kept, err)
		}
	}
}
