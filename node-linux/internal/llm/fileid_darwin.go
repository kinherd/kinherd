// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package llm

import (
	"os"
	"syscall"
)

// oNoFollow makes OpenFile refuse a symlink.
const oNoFollow = syscall.O_NOFOLLOW

// idOf is what identifies the file's content without reading it: the status change time (a file cannot be
// replaced or rewritten without changing it; the modification time can be set back), the device and inode, and
// the owner.
func idOf(fi os.FileInfo) fileID {
	s, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fileID{}
	}
	return fileID{Ctime: s.Ctimespec.Nano(), Dev: int64(s.Dev), Ino: int64(s.Ino), UID: int(s.Uid), ok: true}
}
