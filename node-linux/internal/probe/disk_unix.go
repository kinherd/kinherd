// SPDX-License-Identifier: Apache-2.0

//go:build unix

package probe

import (
	"os"
	"syscall"
)

// volumeOf is the device (volume) of fi.
func volumeOf(fi os.FileInfo) (uint64, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(st.Dev), true
}
