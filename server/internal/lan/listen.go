// SPDX-License-Identifier: Apache-2.0

package lan

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// DefaultPort is the LAN listener's port unless it is taken.
const DefaultPort = 8443

// Listener is the LAN listener: one TCP socket per LAN address (auto mode) or a single fixed one, merged into a
// net.Listener. Connections from addresses that are not private (Private), loopback or link-local are closed at
// once, whatever the socket is bound to: the LAN listener never answers the internet, even where it has to bind
// the wildcard address (inside a bridge-networked container, or an explicit lan.listen ":8443").
type Listener struct {
	port  int
	conns chan net.Conn
	done  chan struct{}

	mu    sync.Mutex
	socks map[string]net.Listener // by bind address
	once  sync.Once
}

// Listen binds the LAN listener.
//
// A fixed address (lan.listen / AIGW_LAN_LISTEN "host:port") binds exactly that, which may be the wildcard, and
// fails when it is taken.
//
// In auto mode (the default) it binds each of addrs on one port, never the wildcard, so a hub that also has a
// public interface (VPS, port-forwarded box) does not expose the LAN listener there. With no addrs it binds the
// wildcard only when wildcardOK (a bridge-networked container: the host publishes the port and its own addresses
// come from AIGW_HOST_ADDRS), else it fails (nothing to serve). The port is, in order of preference, the one used
// last time (remembered in portFile, so the addresses nodes remember stay valid across restarts), DefaultPort,
// the next ten ports, and finally any port free on every address; the port it got is written back to portFile.
func Listen(addr string, auto bool, addrs []netip.Addr, wildcardOK bool, portFile string) (*Listener, error) {
	if !auto {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return nil, err
		}
		return newListener(Port(ln), map[string]net.Listener{addr: ln}), nil
	}
	var hosts []string
	for _, a := range addrs {
		hosts = append(hosts, a.String())
	}
	if len(hosts) == 0 {
		if !wildcardOK {
			return nil, errors.New("no LAN address to listen on")
		}
		hosts = []string{""}
	}
	var tries []int
	if b, err := os.ReadFile(portFile); err == nil {
		if p, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && p > 0 && p < 65536 {
			tries = append(tries, p)
		}
	}
	for p := DefaultPort; p <= DefaultPort+10; p++ {
		tries = append(tries, p)
	}
	tries = append(tries, 0)
	var last error
	for _, p := range tries {
		socks, port, err := bindAll(hosts, p)
		if err != nil {
			last = err
			if errors.Is(err, syscall.EADDRINUSE) || errors.Is(err, syscall.EACCES) {
				continue
			}
			return nil, err
		}
		if portFile != "" {
			_ = os.MkdirAll(filepath.Dir(portFile), 0o700)
			_ = os.WriteFile(portFile, []byte(strconv.Itoa(port)+"\n"), 0o600)
		}
		return newListener(port, socks), nil
	}
	return nil, fmt.Errorf("no free port for the LAN listener: %w", last)
}

// bindAll binds every host on port (0: the port the first bind got).
func bindAll(hosts []string, port int) (map[string]net.Listener, int, error) {
	socks := map[string]net.Listener{}
	for _, h := range hosts {
		a := net.JoinHostPort(h, strconv.Itoa(port))
		ln, err := net.Listen("tcp", a)
		if err != nil {
			for _, l := range socks {
				l.Close()
			}
			return nil, 0, err
		}
		if port == 0 {
			port = Port(ln)
		}
		socks[a] = ln
	}
	return socks, port, nil
}

func newListener(port int, socks map[string]net.Listener) *Listener {
	l := &Listener{port: port, conns: make(chan net.Conn), done: make(chan struct{}), socks: map[string]net.Listener{}}
	for a, s := range socks {
		l.serve(a, s)
	}
	return l
}

// acceptRetry is the pause after an accept error that passes.
const acceptRetry = 100 * time.Millisecond

func (l *Listener) serve(addr string, s net.Listener) {
	l.socks[addr] = s
	go func() {
		failing := false // logged once per series of errors
		for {
			c, err := s.Accept()
			if err != nil {
				var ne net.Error
				passes := errors.As(err, &ne) && ne.Temporary() // as net/http decides it: "too many open files" passes
				if passes && !failing {
					slog.Warn("LAN listener: accepting a connection failed, trying again", "addr", addr, "err", err)
				}
				failing = passes
				select {
				case <-l.done:
					return
				default:
				}
				if passes {
					time.Sleep(acceptRetry)
					continue
				}
				slog.Error("LAN listener stopped on this address, restart needed", "addr", addr, "err", err)
				s.Close() // refuse connections nobody would answer
				l.mu.Lock()
				if l.socks[addr] == s {
					delete(l.socks, addr)
				}
				l.mu.Unlock()
				return
			}
			failing = false
			if !Allowed(c.RemoteAddr()) {
				c.Close()
				continue
			}
			select {
			case l.conns <- c:
			case <-l.done:
				c.Close()
				return
			}
		}
	}()
}

// Allowed reports whether a peer may use the LAN listener: a private (RFC 1918 / ULA), loopback or link-local
// address.
func Allowed(remote net.Addr) bool {
	ta, ok := remote.(*net.TCPAddr)
	if !ok {
		return false
	}
	a, ok := netip.AddrFromSlice(ta.IP)
	if !ok {
		return false
	}
	a = a.Unmap()
	return Private(a) || a.IsLoopback() || a.IsLinkLocalUnicast()
}

// AddAddrs binds addresses that appeared since Listen (auto mode, same port); addresses that went away keep
// their socket until the hub restarts (it no longer accepts anything once the address is gone). A wildcard or
// fixed listener ignores it. Errors are per address and returned joined.
func (l *Listener) AddAddrs(addrs []netip.Addr) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	select {
	case <-l.done:
		return net.ErrClosed
	default:
	}
	for a := range l.socks {
		if h, _, _ := net.SplitHostPort(a); h == "" || h == "::" || h == "0.0.0.0" {
			return nil
		}
	}
	var errs []error
	for _, a := range addrs {
		key := net.JoinHostPort(a.String(), strconv.Itoa(l.port))
		if _, ok := l.socks[key]; ok {
			continue
		}
		s, err := net.Listen("tcp", key)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		l.serve(key, s)
	}
	return errors.Join(errs...)
}

// Accept returns the next connection from any of the sockets.
func (l *Listener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

// Close closes every socket.
func (l *Listener) Close() error {
	l.once.Do(func() {
		close(l.done)
		l.mu.Lock()
		for _, s := range l.socks {
			s.Close()
		}
		l.mu.Unlock()
	})
	return nil
}

// Addr is the first socket's address (for logs).
func (l *Listener) Addr() net.Addr {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, s := range l.socks {
		return s.Addr()
	}
	return &net.TCPAddr{Port: l.port}
}

// Port is the listener's TCP port.
func (l *Listener) Port() int { return l.port }

// Addrs lists the bound addresses (for logs).
func (l *Listener) Addrs() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for a := range l.socks {
		out = append(out, a)
	}
	return out
}

// Port is a listener's TCP port.
func Port(ln net.Listener) int {
	if a, ok := ln.Addr().(*net.TCPAddr); ok {
		return a.Port
	}
	return 0
}
