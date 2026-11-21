// SPDX-License-Identifier: Apache-2.0

// Package clientip works out the real client address and scheme behind Cloudflare and a reverse proxy. Proxy headers are
// believed only when the TCP peer is one of the configured trusted proxies; otherwise they are ignored, so a client
// that reaches the hub directly cannot spoof its address.
package clientip

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// CloudflarePrefixes are Cloudflare's published edge ranges (https://www.cloudflare.com/ips/; refresh from
// https://www.cloudflare.com/ips-v4 and https://www.cloudflare.com/ips-v6). They are the default for the
// cloudflarePrefixes config option.
var CloudflarePrefixes = []string{
	"173.245.48.0/20", "103.21.244.0/22", "103.22.200.0/22", "103.31.4.0/22", "141.101.64.0/18", "108.162.192.0/18",
	"190.93.240.0/20", "188.114.96.0/20", "197.234.240.0/22", "198.41.128.0/17", "162.158.0.0/15", "104.16.0.0/13",
	"104.24.0.0/14", "172.64.0.0/13", "131.0.72.0/22",
	"2400:cb00::/32", "2606:4700::/32", "2803:f800::/32", "2405:b500::/32", "2405:8100::/32", "2a06:98c0::/29", "2c0f:f248::/32",
}

// Resolver extracts client IPs using a fixed set of trusted proxy prefixes.
type Resolver struct {
	trusted []netip.Prefix
	cf      []netip.Prefix // non-empty: CF-Connecting-IP is honoured when the hop before our proxies is Cloudflare
}

// New returns a resolver. cloudflare, when non-empty, enables CF-Connecting-IP for requests whose hop just before
// the trusted proxy chain is inside one of these prefixes (a Cloudflare edge); nil disables the header entirely.
func New(trusted, cloudflare []netip.Prefix) *Resolver {
	return &Resolver{trusted: trusted, cf: cloudflare}
}

func (r *Resolver) isTrusted(a netip.Addr) bool { return in(r.trusted, a) }

func in(ps []netip.Prefix, a netip.Addr) bool {
	a = a.Unmap()
	for _, p := range ps {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// Info is what the resolver learned about one request.
type Info struct {
	IP    string // client address
	HTTPS bool   // original scheme was https
	Proxy bool   // the TCP peer was a trusted proxy
	// Cloudflare: the request passed through Cloudflare (the hop before our proxies is a Cloudflare edge, or it
	// carries Cloudflare's headers, e.g. from a cloudflared tunnel on the LAN). Such a request crossed the internet.
	Cloudflare bool
	// LAN: the client reached the hub over the owner's LAN: its address is private (RFC 1918, IPv6 ULA,
	// link-local or loopback) and the request did not pass through Cloudflare. CGNAT (100.64.0.0/10, e.g. VPN
	// overlays) and public addresses are never LAN. This is the "client → hub" half of a local path.
	LAN bool
}

// cfHeaders are set by Cloudflare's edge (and cloudflared) on every proxied request. Their presence only ever
// makes a request count as NOT local, so a client cannot gain anything by sending them.
var cfHeaders = []string{"CF-Connecting-IP", "CF-Ray", "CF-Visitor", "CF-IPCountry", "Cf-Warp-Tag-Id"}

var defaultCF = func() []netip.Prefix {
	var out []netip.Prefix
	for _, s := range CloudflarePrefixes {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

// PrivateAddr reports whether a is an address that stays inside a home network: RFC 1918, IPv6 ULA (fc00::/7),
// link-local or loopback. CGNAT and public addresses are not.
func PrivateAddr(a netip.Addr) bool {
	a = a.Unmap()
	return a.IsValid() && (a.IsPrivate() || a.IsLoopback() || a.IsLinkLocalUnicast())
}

// PrivateHost reports whether s is a private IP literal (PrivateAddr); host names are not (they may resolve
// anywhere).
func PrivateHost(s string) bool {
	s = strings.TrimSuffix(strings.TrimPrefix(s, "["), "]")
	if i := strings.IndexByte(s, '%'); i >= 0 {
		s = s[:i]
	}
	a, err := netip.ParseAddr(s)
	return err == nil && PrivateAddr(a)
}

func viaCloudflare(req *http.Request) bool {
	for _, h := range cfHeaders {
		if req.Header.Get(h) != "" {
			return true
		}
	}
	return strings.Contains(strings.ToLower(req.Header.Get("Cdn-Loop")), "cloudflare")
}

// Resolve inspects r. Proxy headers are used only when the TCP peer is a trusted proxy:
//  1. X-Forwarded-For is walked right to left, skipping trusted proxies; the first untrusted address is the hop
//     that reached our proxy chain (if every hop is trusted, the left-most one).
//  2. If CF-Connecting-IP is enabled and that hop is a Cloudflare edge address, CF-Connecting-IP (a valid IP) is
//     the client; otherwise the hop itself is. So a LAN client talking to the reverse proxy directly cannot spoof the header.
//  3. X-Forwarded-Proto decides the scheme.
func (r *Resolver) Resolve(req *http.Request) Info {
	info := r.resolve(req)
	if viaCloudflare(req) {
		info.Cloudflare = true
	}
	if a, err := netip.ParseAddr(info.IP); err == nil && !info.Cloudflare && PrivateAddr(a) {
		info.LAN = true
	}
	return info
}

func (r *Resolver) resolve(req *http.Request) Info {
	peer := peerAddr(req.RemoteAddr)
	info := Info{IP: peer.String(), HTTPS: req.TLS != nil}
	if !peer.IsValid() {
		info.IP = req.RemoteAddr
		return info
	}
	if in(r.cf, peer) || in(defaultCF, peer) {
		info.Cloudflare = true
	}
	if !r.isTrusted(peer) {
		return info
	}
	info.Proxy = true
	if p := strings.ToLower(strings.TrimSpace(firstValue(req.Header.Get("X-Forwarded-Proto")))); p == "https" || p == "http" {
		info.HTTPS = p == "https"
	}
	var hops []string
	for _, h := range req.Header.Values("X-Forwarded-For") {
		hops = append(hops, strings.Split(h, ",")...)
	}
	hop := peer
	for i := len(hops) - 1; i >= 0; i-- {
		a, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			break // a garbage hop: stop believing anything further left
		}
		hop = a.Unmap()
		if !r.isTrusted(hop) {
			break
		}
	}
	info.IP = hop.String()
	if in(r.cf, hop) || in(defaultCF, hop) {
		info.Cloudflare = true
	}
	if len(r.cf) > 0 && in(r.cf, hop) {
		if a, err := netip.ParseAddr(strings.TrimSpace(req.Header.Get("CF-Connecting-IP"))); err == nil {
			info.IP = a.Unmap().String()
		}
	}
	return info
}

func peerAddr(remote string) netip.Addr {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	a, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}
	}
	return a.Unmap()
}

func firstValue(v string) string {
	if i := strings.IndexByte(v, ','); i >= 0 {
		return v[:i]
	}
	return v
}

// Truncate shortens an address for storage: the /24 network of an IPv4 address ("203.0.113.0/24") and the /48 of
// an IPv6 address ("2001:db8:1::/48"). Anything that is not an address becomes "".
func Truncate(ip string) string {
	a, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil {
		return ""
	}
	a = a.Unmap()
	bits := 48
	if a.Is4() {
		bits = 24
	}
	p, err := a.WithZone("").Prefix(bits)
	if err != nil {
		return ""
	}
	return p.String()
}
