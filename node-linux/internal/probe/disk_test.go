// SPDX-License-Identifier: Apache-2.0

package probe

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDiskReadMBps(t *testing.T) {
	oldMin, oldBytes := diskReadMinBytes, diskReadBytes
	t.Cleanup(func() {
		diskReadMinBytes, diskReadBytes = oldMin, oldBytes
		diskMu.Lock()
		diskCache = map[uint64]int{}
		diskMu.Unlock()
	})
	diskReadMinBytes, diskReadBytes = 1<<20, 4<<20
	d := t.TempDir()
	small := filepath.Join(d, "small.gguf")
	if err := os.WriteFile(small, make([]byte, 1000), 0o600); err != nil {
		t.Fatal(err)
	}
	if v := DiskReadMBps(small); v != 0 {
		t.Fatalf("small file: %d", v)
	}
	if v := DiskReadMBps(filepath.Join(d, "missing.gguf")); v != 0 || DiskReadMBps(d) != 0 {
		t.Fatalf("missing file or directory: %d", v)
	}
	big := filepath.Join(d, "model.gguf")
	if err := os.WriteFile(big, make([]byte, 8<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(big)
	if err != nil {
		t.Fatal(err)
	}
	v := DiskReadMBps(big)
	if v <= 0 {
		t.Fatalf("no figure: %d", v)
	}
	// once per volume: another file on it gets the cached figure without a read
	other := filepath.Join(d, "other.gguf")
	if err := os.WriteFile(other, make([]byte, 2<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	diskReadFor = 0 // a new read would give no figure now
	defer func() { diskReadFor = 3 * time.Second }()
	if got := DiskReadMBps(other); got != v {
		t.Fatalf("not cached per volume: %d, then %d", v, got)
	}
	after, _ := os.Stat(big)
	if !after.ModTime().Equal(before.ModTime()) || after.Size() != before.Size() {
		t.Fatal("the probe changed the file")
	}
}
