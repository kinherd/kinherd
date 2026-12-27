// SPDX-License-Identifier: Apache-2.0

package update

import (
	"os"
	"path/filepath"
	"testing"
)

// A copy that fails part way (a full disk; here the source is a directory, so the read fails after the
// destination was created) must not leave <exe>.new or the staging directory behind.
func TestInstallFailureLeavesNoPartialFiles(t *testing.T) {
	f := setup(t, "0.1.0")
	stage := filepath.Join(f.u.StateDir, "update", "r1")
	bin := filepath.Join(stage, "kinherd-node")
	if err := os.MkdirAll(bin, 0o755); err != nil { // a directory: open works, the copy fails
		t.Fatal(err)
	}
	s := &Staged{Dir: stage, Bin: bin}
	s.Manifest = &Manifest{Version: "0.2.0"}
	if err := f.u.Install(s); err == nil {
		t.Fatal("install of an unreadable binary succeeded")
	}
	if _, err := os.Stat(f.u.Exe + ".new"); !os.IsNotExist(err) {
		t.Fatalf("partial %s.new left behind (stat err %v)", f.u.Exe, err)
	}
	if b, _ := os.ReadFile(f.u.Exe); string(b) != string(script("0.1.0")) {
		t.Fatal("running binary changed by a failed install")
	}
	if _, err := os.Stat(filepath.Join(f.u.StateDir, "update")); !os.IsNotExist(err) {
		t.Fatalf("staging directory left behind (stat err %v)", err)
	}
}
