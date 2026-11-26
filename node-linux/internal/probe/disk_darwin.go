// SPDX-License-Identifier: Apache-2.0

package probe

import (
	"os"

	"golang.org/x/sys/unix"
)

// noCache makes reads of f bypass the page cache (F_NOCACHE).
func noCache(f *os.File, _ int64) { _, _ = unix.FcntlInt(f.Fd(), unix.F_NOCACHE, 1) }
