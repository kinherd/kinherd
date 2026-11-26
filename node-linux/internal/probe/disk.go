// SPDX-License-Identifier: Apache-2.0

package probe

import (
	"io"
	"os"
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
	diskMu    sync.Mutex
	diskCache = map[uint64]int{} // volume (st_dev) → MB/s
)

// DiskReadMBps is the sequential read speed (MB/s) of the volume that holds file, measured by reading file
// itself from its start: at most 256 MB or 3 seconds, without writing anything, with the page cache bypassed where
// the system allows it (macOS F_NOCACHE; Linux drops the clean cached pages of the range read first). It is
// measured once per volume and process. 0 when it cannot be measured (no such file, smaller than 32 MB).
// Recipes match on it (match.minDiskReadMBps, docs/RECIPES.md): models used through mmap page from disk.
func DiskReadMBps(file string) int {
	fi, err := os.Stat(file)
	if err != nil || !fi.Mode().IsRegular() {
		return 0
	}
	dev, ok := volumeOf(fi)
	diskMu.Lock()
	defer diskMu.Unlock() // one probe at a time: two at once would measure each other
	if ok {
		if v, hit := diskCache[dev]; hit {
			return v
		}
	}
	v := readSpeed(file, min(fi.Size(), diskReadBytes))
	if ok && v > 0 {
		diskCache[dev] = v
	}
	return v
}

func readSpeed(file string, n int64) int {
	if n < diskReadMinBytes {
		return 0
	}
	f, err := os.Open(file)
	if err != nil {
		return 0
	}
	defer f.Close()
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
