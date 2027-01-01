// SPDX-License-Identifier: Apache-2.0

package lan

import (
	"bytes"
	"errors"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// failingListener returns errs, one per Accept, before it accepts.
type failingListener struct {
	net.Listener
	errs chan error
}

func (f *failingListener) Accept() (net.Conn, error) {
	select {
	case err := <-f.errs:
		return nil, err
	default:
		return f.Listener.Accept()
	}
}

func listenFailing(t *testing.T, errs ...error) *Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &failingListener{ln, make(chan error, len(errs))}
	for _, err := range errs {
		f.errs <- err
	}
	l := newListener(Port(ln), map[string]net.Listener{ln.Addr().String(): f})
	t.Cleanup(func() { l.Close(); ln.Close() })
	return l
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuffer) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

func captureLog(t *testing.T) *lockedBuffer {
	t.Helper()
	old, b := slog.Default(), &lockedBuffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(b, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return b
}

func acceptErr(errno syscall.Errno) error {
	return &net.OpError{Op: "accept", Net: "tcp", Err: os.NewSyscallError("accept", errno)}
}

// "Too many open files" passes: the listener goes on and says so once.
func TestListenerSurvivesTooManyOpenFiles(t *testing.T) {
	log := captureLog(t)
	l := listenFailing(t, acceptErr(syscall.EMFILE), acceptErr(syscall.ENFILE), acceptErr(syscall.EMFILE))
	got := make(chan error, 1)
	go func() {
		c, err := l.Accept()
		if err == nil {
			c.Close()
		}
		got <- err
	}()
	c, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	select {
	case err := <-got:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(3 * time.Second):
		t.Errorf("no connection is accepted any more; sockets known: %v", l.Addrs())
	}
	if n := strings.Count(log.String(), "trying again"); n != 1 {
		t.Errorf("%d log lines for one series of errors, want 1:\n%s", n, log)
	}
}

// Any other accept error ends that address: its socket is closed and the log says what to do. Close logs nothing.
func TestListenerLogsPermanentError(t *testing.T) {
	log := captureLog(t)
	l := listenFailing(t, acceptErr(syscall.EINVAL))
	addr := (&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: l.Port()}).String()
	for i := 0; len(l.Addrs()) > 0 && i < 100; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(log.String(), "restart needed") {
		t.Errorf("log: %q", log)
	}
	if c, err := net.Dial("tcp", addr); !errors.Is(err, syscall.ECONNREFUSED) {
		if err == nil {
			c.Close()
		}
		t.Errorf("dial: %v, want connection refused", err)
	}

	log2 := captureLog(t)
	l = listenFailing(t)
	l.Close()
	time.Sleep(50 * time.Millisecond)
	if log2.String() != "" {
		t.Errorf("a normal close logged %q", log2)
	}
}
