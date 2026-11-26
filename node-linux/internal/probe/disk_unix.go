// SPDX-License-Identifier: Apache-2.0

//go:build unix

package probe

import (
	"os"
	"syscall"
)

// openNonBlock opens path for reading with O_NONBLOCK (a FIFO does not block the open).
func openNonBlock(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}

// volumeOf is the device (volume) of fi.
func volumeOf(fi os.FileInfo) (uint64, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(st.Dev), true
}
