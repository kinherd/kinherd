// SPDX-License-Identifier: Apache-2.0

//go:build linux

package probe

import "syscall"

func uname() (string, string) {
	var u syscall.Utsname
	if syscall.Uname(&u) != nil {
		return "", ""
	}
	return cstr(u.Release[:]), cstr(u.Machine[:])
}

func statfs(dir string) (uint64, uint64, error) {
	var s syscall.Statfs_t
	if err := syscall.Statfs(dir, &s); err != nil {
		return 0, 0, err
	}
	return s.Bavail * uint64(s.Bsize), s.Blocks * uint64(s.Bsize), nil
}
