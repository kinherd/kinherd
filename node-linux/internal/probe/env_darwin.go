// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package probe

import "syscall"

func uname() (string, string) {
	rel, _ := syscall.Sysctl("kern.osrelease")
	mach, _ := syscall.Sysctl("hw.machine")
	return rel, mach
}

func statfs(dir string) (uint64, uint64, error) {
	var s syscall.Statfs_t
	if err := syscall.Statfs(dir, &s); err != nil {
		return 0, 0, err
	}
	return uint64(s.Bavail) * uint64(s.Bsize), s.Blocks * uint64(s.Bsize), nil
}
