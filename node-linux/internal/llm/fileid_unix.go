// SPDX-License-Identifier: Apache-2.0

//go:build linux || darwin

package llm

import (
	"os"
	"path/filepath"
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
	return fileID{Ctime: ctimeNs(s), Dev: int64(s.Dev), Ino: int64(s.Ino), UID: int(s.Uid), GID: int(s.Gid), ok: true}
}

// lockPins takes an exclusive lock on the pin file across processes (a node and `kinherd-node pin`), held until
// the returned function runs.
func lockPins(pinFile string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(pinFile), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(pinFile+".lock", os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, nil
}
