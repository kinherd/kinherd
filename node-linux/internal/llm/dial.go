// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// OwnSocket refuses anything at path that is not a unix socket of this user (a symlink included).
func OwnSocket(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); fi.Mode()&os.ModeSocket == 0 || !ok || int(st.Uid) != os.Getuid() {
		return fmt.Errorf("%s is not a unix socket of this user", path)
	}
	return nil
}

// dialEngine connects to llama-server's socket once its process is known (want): the socket must be one of this
// user's, not a symlink (llama-server can write its directory), dialled through the directory it is in (dir, an
// open file of it, when the system can: Linux), and the process at the other end must be llama-server's own.
func dialEngine(ctx context.Context, d *net.Dialer, sock string, dir *os.File, want int) (net.Conn, error) {
	if want <= 0 {
		return nil, errors.New("llama-server's process is not known yet")
	}
	if err := OwnSocket(sock); err != nil {
		return nil, err
	}
	path := sock
	if dir != nil && sandboxGOOS == "linux" { // the directory as opened, whatever its path names now
		fd, err := syscall.Dup(int(dir.Fd())) // its own descriptor: the node may close dir meanwhile
		if err != nil {
			return nil, err
		}
		defer syscall.Close(fd)
		path = fmt.Sprintf("/proc/self/fd/%d/%s", fd, filepath.Base(sock))
	}
	c, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	pid, uid, err := peerPID(c)
	switch {
	case err != nil:
		c.Close()
		return nil, fmt.Errorf("the peer of %s: %v", sock, err)
	case pid != want || uid != os.Getuid():
		c.Close()
		return nil, fmt.Errorf("%s is served by process %d (uid %d), not llama-server (%d)", sock, pid, uid, want)
	}
	return c, nil
}

// PeerPID is the process id and uid of the other end of a unix socket connection (an error where the system
// cannot tell).
func PeerPID(c net.Conn) (pid, uid int, err error) { return peerPID(c) }

// takesSocket reports whether the llama-server at bin can listen on a unix socket (`--host PATH.sock`): its help
// text says so. A build with shared libraries has that text in libllama-common, so the pinned libllama* libraries
// (watch) that the binary links count too; one that only lies in the same directory does not.
func takesSocket(bin string, watch []Watch) bool {
	if socketCapable(bin) {
		return true
	}
	return slices.ContainsFunc(linkedLlamaLibs(bin), func(l string) bool {
		return strings.HasPrefix(filepath.Base(l), "libllama") &&
			slices.ContainsFunc(watch, func(w Watch) bool { return w.Path == l && !w.dir }) && socketCapable(l)
	})
}

// socketCapable is socketSupport; tests replace it.
var socketCapable = socketSupport

// socketSupport reports whether the program or library file holds llama-server's help text for unix sockets.
func socketSupport(file string) bool {
	f, err := os.Open(file)
	if err != nil {
		return false
	}
	defer f.Close()
	return containsStream(f, []byte("UNIX socket"))
}

func containsStream(r io.Reader, needle []byte) bool {
	buf := make([]byte, 1<<20)
	var tail []byte
	for {
		n, err := r.Read(buf)
		if n > 0 {
			chunk := append(tail, buf[:n]...)
			if bytes.Contains(chunk, needle) {
				return true
			}
			if k := len(needle) - 1; len(chunk) > k {
				tail = append([]byte(nil), chunk[len(chunk)-k:]...)
			} else {
				tail = chunk
			}
		}
		if err != nil {
			return false
		}
	}
}
