// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"log/slog"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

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

// The warning keeps a private or loopback peer whole and shortens a public one to its network, like the hub's
// other address records.
func TestProxyHintPeerAddress(t *testing.T) {
	for _, c := range []struct{ peer, want, not string }{
		{"203.0.113.9", "203.0.113.0/24", "203.0.113.9"},
		{"2001:db8:1:2::5", "2001:db8:1::/48", "2001:db8:1:2::5"},
		{"192.168.1.40", "192.168.1.40", "192.168.1.0/24"},
	} {
		e := newEnv(t, nil)
		var buf bytes.Buffer
		old := slog.Default()
		slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
		r := httptest.NewRequest("GET", "/livez", nil)
		r.RemoteAddr = netip.AddrPortFrom(netip.MustParseAddr(c.peer), 40000).String()
		r.Header.Set("X-Forwarded-For", "198.51.100.1")
		e.srv.Handler().ServeHTTP(httptest.NewRecorder(), r)
		slog.SetDefault(old)
		logged, shown := buf.String(), e.srv.proxyWarning()
		if !strings.Contains(logged, `"peer":"`+c.want+`"`) || !strings.Contains(shown, c.want) {
			t.Errorf("%s: want %s in log and dashboard: %s / %s", c.peer, c.want, logged, shown)
		}
		if strings.Contains(logged, c.not) || strings.Contains(shown, c.not) {
			t.Errorf("%s: %q must not appear: %s / %s", c.peer, c.not, logged, shown)
		}
	}
}
