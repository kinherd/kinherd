// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"log/slog"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
)

// A request with X-Forwarded-For from a peer that is not a trusted proxy means the proxy setting does not match how
// the hub is reached (deploy/README.md "Client addresses and local-only"): one WARN line, and the dashboard says so.
func TestForwardedFromUntrustedPeerWarns(t *testing.T) {
	e := newEnv(t, nil) // trusts 127.0.0.0/8 and ::1
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	defer slog.SetDefault(old)
	h := e.srv.Handler()
	send := func(peer, xff string) {
		r := httptest.NewRequest("GET", "/livez", nil)
		r.RemoteAddr = peer + ":40000"
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		h.ServeHTTP(httptest.NewRecorder(), r)
	}
	send("127.0.0.1", "203.0.113.7") // trusted proxy: fine
	send("172.31.250.1", "")         // a direct client: fine
	if strings.Contains(buf.String(), "AIGW_TRUSTED_PROXIES") || e.srv.proxyWarning() != "" {
		t.Fatalf("warned without cause: %s / %q", buf.String(), e.srv.proxyWarning())
	}
	send("172.31.250.1", "203.0.113.7")
	send("172.31.250.1", "203.0.113.8")
	if n := strings.Count(buf.String(), `"peer":"172.31.250.1"`); n != 1 || !strings.Contains(buf.String(), `"level":"WARN"`) ||
		!strings.Contains(buf.String(), "172.31.250.1") {
		t.Fatalf("want one WARN line naming the peer, got %d: %s", n, buf.String())
	}
	if w := e.srv.proxyWarning(); !strings.Contains(w, "172.31.250.1") || !strings.Contains(w, "AIGW_TRUSTED_PROXIES") {
		t.Fatalf("dashboard warning %q", w)
	}
}

// At startup: PUBLIC_BASE is https, the hub itself serves plain http (so a proxy terminates TLS), and no proxy is
// trusted: every proxied client would get the proxy's address.
func TestStartupProxyWarning(t *testing.T) {
	c := config.Default()
	c.PublicBase = "https://hub.example.com"
	if w := startupProxyWarning(c); !strings.Contains(w, "AIGW_TRUSTED_PROXIES") {
		t.Errorf("https base, no proxies: %q", w)
	}
	c.TrustedPrefixes = []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}
	if w := startupProxyWarning(c); w != "" {
		t.Errorf("with a trusted proxy: %q", w)
	}
	c.TrustedPrefixes, c.PublicBase = nil, "http://192.168.1.20:8080"
	if w := startupProxyWarning(c); w != "" {
		t.Errorf("plain http base (no proxy): %q", w)
	}
	c.PublicBase, c.TLS.Cert = "https://hub.example.com", "/etc/hub/cert.pem"
	if w := startupProxyWarning(c); w != "" {
		t.Errorf("hub terminates TLS itself: %q", w)
	}
}

// hintRun sends one request with X-Forwarded-For from peer and returns the WARN log and the dashboard text.
func hintRun(t *testing.T, e *env, peer string) (logged, shown string) {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	defer slog.SetDefault(old)
	r := httptest.NewRequest("GET", "/livez", nil)
	r.RemoteAddr = netip.AddrPortFrom(netip.MustParseAddr(peer), 40000).String()
	r.Header.Set("X-Forwarded-For", "198.51.100.1")
	e.srv.Handler().ServeHTTP(httptest.NewRecorder(), r)
	return buf.String(), e.srv.proxyWarning()
}

// Only a private or loopback peer can be a reverse proxy in front of the hub. A public peer that sends
// X-Forwarded-For is a client behind some forward proxy or VPN: no warning, and its address is not shown.
func TestProxyHintPeerAddress(t *testing.T) {
	for _, c := range []struct {
		peer string
		warn bool
	}{
		{"203.0.113.9", false},
		{"2001:db8:1:2::5", false},
		{"192.168.1.40", true},
		{"172.31.250.1", true},
		{"::1", true},
	} {
		e := newEnv(t, func(c *config.Config) { c.TrustedPrefixes = nil })
		logged, shown := hintRun(t, e, c.peer)
		if !c.warn {
			if strings.Contains(logged, "AIGW_TRUSTED_PROXIES") || shown != "" {
				t.Errorf("%s: public peer warned: %s / %q", c.peer, logged, shown)
			}
			continue
		}
		if !strings.Contains(logged, `"peer":"`+c.peer+`"`) || !strings.Contains(shown, c.peer) {
			t.Errorf("%s: want the whole address in log and dashboard: %s / %s", c.peer, logged, shown)
		}
		if strings.Contains(shown, "/24") || strings.Contains(shown, "/48") {
			t.Errorf("%s: dashboard names a network: %s", c.peer, shown)
		}
		if !strings.Contains(shown, "reverse proxy's own address") || !strings.Contains(logged, "reverse proxy's own address") {
			t.Errorf("%s: want the advice to add the reverse proxy's own address: %s / %s", c.peer, logged, shown)
		}
	}
}

// A hub that terminates TLS itself is reached without a reverse proxy: X-Forwarded-For from a private peer is a
// client's own header, not a sign of a proxy that is not trusted.
func TestProxyHintSkippedWithOwnTLS(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.TrustedPrefixes = nil })
	e.srv.cfg.TLS.Cert = "/etc/hub/cert.pem" // only the setting is read; the handler runs on plain httptest
	if logged, shown := hintRun(t, e, "192.168.1.40"); strings.Contains(logged, "AIGW_TRUSTED_PROXIES") || shown != "" {
		t.Fatalf("own TLS: warned: %s / %q", logged, shown)
	}
}

// The dashboard box goes away a day after the last such request.
func TestProxyHintExpires(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.TrustedPrefixes = nil })
	if _, shown := hintRun(t, e, "192.168.1.40"); shown == "" {
		t.Fatal("no warning")
	}
	e.srv.proxyHint.mu.Lock()
	e.srv.proxyHint.lastHit = time.Now().Add(-25 * time.Hour)
	e.srv.proxyHint.mu.Unlock()
	if w := e.srv.proxyWarning(); w != "" {
		t.Fatalf("still shown after 25 h without a hit: %q", w)
	}
}

// In hosted mode addresses are stored shortened; the warning then names no address at all rather than a network.
func TestProxyHintHostedNamesNoNetwork(t *testing.T) {
	e := hostedEnv(t)
	logged, shown := hintRun(t, e, "172.31.250.1")
	if shown == "" || !strings.Contains(logged, "AIGW_TRUSTED_PROXIES") {
		t.Fatalf("no warning: %s / %q", logged, shown)
	}
	if strings.Contains(logged, "172.31.250.") || strings.Contains(shown, "172.31.250.") {
		t.Fatalf("hosted: address or network shown: %s / %s", logged, shown)
	}
}
