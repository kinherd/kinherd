// SPDX-License-Identifier: Apache-2.0

package probe

import (
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Bounds of one disk read probe: at most diskReadBytes or diskReadFor, whichever comes first; a probe that read
// less than diskReadMinBytes gives no figure (a small file says little about the volume).
var (
	diskReadBytes    int64 = 256 << 20
	diskReadFor            = 3 * time.Second
	diskReadMinBytes int64 = 32 << 20
)

var (
	diskMu      sync.Mutex
	diskCache   = map[uint64]int{}  // volume (st_dev) → MB/s
	diskPending = map[string]bool{} // directories with a probe that has not returned (a hung mount?)
	diskGrace   = 2 * time.Second   // on top of diskReadFor: the hard deadline of one probe
	diskHook    func()              // tests: runs first in the probe goroutine (makes it hang)
)

// DiskReadMBps is the sequential read speed (MB/s) of the volume that holds file, measured by reading file
// itself from its start: at most 256 MB or 3 seconds, without writing anything, with the page cache bypassed where
// the system allows it (macOS F_NOCACHE; Linux drops the clean cached pages of the range read first). It is
// measured once per volume and process. 0 when it cannot be measured (no such file, not a regular file, smaller
// than 32 MB) or did not finish within its deadline (a hung mount: the probe is given up on, and the directory is
// not probed again while it hangs). It never blocks longer than diskReadFor + diskGrace.
// Recipes match on it (match.minDiskReadMBps, docs/RECIPES.md): models used through mmap page from disk.
func DiskReadMBps(file string) int {
	dir := filepath.Dir(file)
	diskMu.Lock()
	if diskPending[dir] {
		diskMu.Unlock()
		return 0
	}
	diskPending[dir] = true
	diskMu.Unlock()
	done := make(chan int, 1)
	hook, limit := diskHook, diskReadFor+diskGrace // read before the goroutine, which may outlive this call
	go func() {                                    // the file system calls: a hung mount blocks only this goroutine
		if hook != nil {
			hook()
		}
		v := probeFile(file)
		diskMu.Lock()
		delete(diskPending, dir)
		diskMu.Unlock()
		done <- v
	}()
	t := time.NewTimer(limit)
	defer t.Stop()
	select {
	case v := <-done:
		return v
	case <-t.C:
		return 0
	}
}

// probeFile measures file's volume, or returns its cached figure.
func probeFile(file string) int {
	fi, err := os.Stat(file)
	if err != nil || !fi.Mode().IsRegular() {
		return 0
	}
	dev, ok := volumeOf(fi)
	if ok {
		diskMu.Lock()
		v, hit := diskCache[dev]
		diskMu.Unlock()
		if hit {
			return v
		}
	}
	v := readSpeed(file, fi, min(fi.Size(), diskReadBytes))
	if ok && v > 0 {
		diskMu.Lock()
		diskCache[dev] = v
		diskMu.Unlock()
	}
	return v
}

func readSpeed(file string, want os.FileInfo, n int64) int {
	if n < diskReadMinBytes {
		return 0
	}
	f, err := openNonBlock(file) // a FIFO swapped in after the stat must not block the open
	if err != nil {
		return 0
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() || !os.SameFile(fi, want) {
		return 0 // not the regular file that was checked
	}
	noCache(f, n)
	buf := make([]byte, 4<<20)
	var read int64
	start := time.Now()
	deadline := start.Add(diskReadFor)
	for read < n && time.Now().Before(deadline) {
		k, err := f.Read(buf[:min(int64(len(buf)), n-read)])
		read += int64(k)
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0
		}
	}
	el := time.Since(start).Seconds()
	if read < diskReadMinBytes || el <= 0 {
		return 0
	}
	return int(float64(read) / (1 << 20) / el)
}
