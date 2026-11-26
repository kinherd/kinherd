// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package llm

import (
	"errors"
	"net"

	"golang.org/x/sys/unix"
)

// peerPID is the process id of the other end of a unix socket connection (LOCAL_PEERPID), and its uid.
func peerPID(c net.Conn) (pid, uid int, err error) {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return 0, 0, errors.New("not a unix socket")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return 0, 0, err
	}
	var cerr error
	if err := raw.Control(func(fd uintptr) {
		pid, cerr = unix.GetsockoptInt(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERPID)
		if cerr == nil {
			var cr *unix.Xucred
			if cr, cerr = unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED); cerr == nil {
				uid = int(cr.Uid)
			}
		}
	}); err != nil {
		return 0, 0, err
	}
	return pid, uid, cerr
}
