// SPDX-License-Identifier: Apache-2.0

package probe

import (
	"os"

	"golang.org/x/sys/unix"
)

// noCache drops the clean cached pages of f's first n bytes (POSIX_FADV_DONTNEED writes nothing), so the read
// comes from the disk.
func noCache(f *os.File, n int64) { _ = unix.Fadvise(int(f.Fd()), 0, n, unix.FADV_DONTNEED) }
