// SPDX-License-Identifier: Apache-2.0

//go:build unix

package probe

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A hung probe (a hung mount) gives no figure within its deadline, and the directory is not probed again while
// it hangs; a FIFO, also one swapped in after the check, never blocks.
func TestDiskReadMBpsHungAndFIFO(t *testing.T) {
	d := t.TempDir()
	model := filepath.Join(d, "model.gguf")
	if err := os.WriteFile(model, make([]byte, 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	oldHook, oldFor, oldGrace := diskHook, diskReadFor, diskGrace
	diskHook, diskReadFor, diskGrace = func() { <-release }, 50*time.Millisecond, 50*time.Millisecond
	start := time.Now()
	if v := DiskReadMBps(model); v != 0 {
		t.Fatalf("hung probe: %d", v)
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("hung probe blocked %s", el)
	}
	diskHook = nil
	start = time.Now()
	if v := DiskReadMBps(filepath.Join(d, "other.gguf")); v != 0 || time.Since(start) > 50*time.Millisecond {
		t.Fatalf("a second probe of the hung directory: %d after %s", v, time.Since(start))
	}
	close(release)
	diskHook, diskReadFor, diskGrace = oldHook, oldFor, oldGrace
	for i := 0; i < 100; i++ { // the given-up probe finishes and clears its directory
		diskMu.Lock()
		p := diskPending[d]
		diskMu.Unlock()
		if !p {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	fifo := filepath.Join(d, "fifo.gguf")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip("mkfifo:", err)
	}
	if v := DiskReadMBps(fifo); v != 0 {
		t.Fatalf("fifo: %d", v)
	}
	fi, _ := os.Stat(model)
	oldMin := diskReadMinBytes
	diskReadMinBytes = 1
	defer func() { diskReadMinBytes = oldMin }()
	done := make(chan int, 1)
	go func() { done <- readSpeed(fifo, fi, 1<<20) }() // the stat saw a regular file; the open finds a FIFO
	select {
	case v := <-done:
		if v != 0 {
			t.Fatalf("swapped fifo measured: %d", v)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("open of a swapped-in fifo blocked")
	}
}
