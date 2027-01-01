// SPDX-License-Identifier: Apache-2.0

package server

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"kinherd.dev/hub/server/internal/clientip"
	"kinherd.dev/hub/server/internal/config"
)

// Warnings when the trusted-proxy setting does not match how the hub is reached (deploy/README.md "Client
// addresses and local-only"). Two cheap checks, neither of which stops the hub:
//   - at startup: PUBLIC_BASE is https, the hub serves plain http itself (so a proxy terminates TLS in front of
//     it) and AIGW_TRUSTED_PROXIES is empty;
//   - per request on the main listener: X-Forwarded-For arrives from a private or loopback TCP peer that is not a
//     trusted proxy, and the hub does not terminate TLS itself. A reverse proxy in front of the hub runs on the
//     same machine or network and sets that header, so its address is then missing from AIGW_TRUSTED_PROXIES (for
//     example after a host-networking setup is started without its override, or the other way round). Public
//     peers are skipped: they are clients behind some forward proxy or VPN. Logged at most once an hour, shown on
//     the dashboard overview until a day passes without such a request.

const (
	proxyHintEvery = time.Hour      // at most one log line per hour
	proxyHintKeep  = 24 * time.Hour // the dashboard box clears a day after the last such request
)

type proxyHint struct {
	mu      sync.Mutex
	startup string    // startupProxyWarning, set once in New
	peer    string    // last untrusted peer that sent X-Forwarded-For
	since   time.Time // first such request
	lastHit time.Time // latest such request; the warning clears a day after it
	logged  time.Time
}

// startupProxyWarning returns a warning for a configuration in which proxied clients cannot get their own address,
// or "".
func startupProxyWarning(c config.Config) string {
	if len(c.TrustedPrefixes) == 0 && c.TLS.Cert == "" && strings.HasPrefix(c.PublicBase, "https://") {
		return "PUBLIC_BASE is https but this hub serves plain http and AIGW_TRUSTED_PROXIES is empty: the reverse " +
			"proxy in front of it is not trusted, so every proxied client gets the proxy's address. Set " +
			"AIGW_TRUSTED_PROXIES to the address the proxy's connections arrive from (deploy/README.md)"
	}
	return ""
}

func (s *Server) initProxyHint() {
	if w := startupProxyWarning(s.cfg); w != "" {
		s.proxyHint.startup = w
		slog.Warn(w)
	}
}

// noteForwarded records a request whose X-Forwarded-For was ignored because its peer is not a trusted proxy.
func (s *Server) noteForwarded(r *http.Request, ci clientip.Info) {
	if ci.Proxy || s.cfg.TLS.Cert != "" || r.Header.Get("X-Forwarded-For") == "" {
		return
	}
	if a, err := netip.ParseAddr(ci.IP); err != nil || !clientip.PrivateAddr(a) {
		return
	}
	peer := s.hintIP(ci.IP)
	if peer != ci.IP {
		peer = "a local address (not shown: hosted mode stores addresses shortened)"
	}
	now := time.Now()
	h := &s.proxyHint
	h.mu.Lock()
	if h.since.IsZero() || now.Sub(h.lastHit) >= proxyHintKeep {
		h.since = now
	}
	h.peer, h.lastHit = peer, now
	log := h.logged.IsZero() || now.Sub(h.logged) >= proxyHintEvery
	if log {
		h.logged = now
	}
	h.mu.Unlock()
	if log {
		slog.Warn("X-Forwarded-For arrived from a local address not in AIGW_TRUSTED_PROXIES: clients behind that proxy get its "+
			"address, which also decides local-only, lock-outs and limits; if a reverse proxy runs in front of this hub, add "+
			"your reverse proxy's own address, as the hub sees it, to AIGW_TRUSTED_PROXIES (deploy/README.md \"Client "+
			"addresses and local-only\")", "peer", peer,
			"trustedProxies", strings.Join(s.cfg.TrustedProxies, ","))
	}
}

// hintIP is the peer address as the warning logs and shows it: the hub's stored form (storedIP), and a public
// address only as its /24 or /48 network (noteForwarded only passes private ones; kept as a guard).
func (s *Server) hintIP(ip string) string {
	v := s.storedIP(ip)
	if a, err := netip.ParseAddr(v); err == nil && !clientip.PrivateAddr(a) {
		return clientip.Truncate(v)
	}
	return v
}

// proxyWarning is the text for the dashboard overview, or "".
func (s *Server) proxyWarning() string {
	h := &s.proxyHint
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	if h.startup != "" {
		out = append(out, h.startup+".")
	}
	if h.peer != "" && time.Since(h.lastHit) >= proxyHintKeep {
		h.peer, h.since = "", time.Time{}
	}
	if h.peer != "" {
		out = append(out, fmt.Sprintf("Since %s, requests from %s carry X-Forwarded-For, but that address is not in "+
			"AIGW_TRUSTED_PROXIES: the clients behind it all get it as their address. If a reverse proxy runs in front of "+
			"this hub, add your reverse proxy's own address, as the hub sees it, to AIGW_TRUSTED_PROXIES and restart the "+
			"hub (deploy/README.md, \"Client addresses and local-only\"). This note clears a day after the last such "+
			"request.", h.since.UTC().Format(time.RFC3339), h.peer))
	}
	return strings.Join(out, " ")
}
