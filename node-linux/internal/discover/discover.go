// SPDX-License-Identifier: Apache-2.0

// Package discover finds hubs on the local network over mDNS/DNS-SD (_aigw._tcp, docs/NODE_PROTOCOL.md
// "LAN-first"). An announcement is unauthenticated: it only tells the node where a hub claims to be. Pairing still
// needs the user's confirmation of the hub name and fingerprint plus the pairing code or the admin's approval, and
// the hub link only dials discovered endpoints pinned to a certificate the hub advertised over an authenticated link.
package discover

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hashicorp/mdns"

	"kinherd.dev/hub/node-linux/internal/hub"
)

// ServiceType is the hub's DNS-SD service type.
const ServiceType = "_aigw._tcp"

// Hub is one discovered hub.
type Hub struct {
	Instance   string       // DNS-SD instance name
	Name       string       // TXT name (the hub's name)
	CertSHA256 string       // TXT fp: the LAN certificate's SHA-256, the fingerprint the user confirms
	PublicURL  string       // TXT pub, "" when the hub has none
	Port       int          // LAN listener port (SRV)
	APIPort    int          // TXT api: main listener port
	APITLS     bool         // TXT apitls=1
	Version    string       // TXT ver
	Addrs      []netip.Addr // private addresses (A/AAAA)
}

// Fingerprint is how people compare a certificate SHA-256: all 64 hex digits, upper case, in 16 groups of four,
// exactly as the hub's dashboard (Add device) shows it. Never shortened: a certificate can be ground to match a
// short prefix.
func Fingerprint(sha string) string {
	sha = strings.ToUpper(sha)
	if len(sha) != 64 {
		return sha
	}
	var b strings.Builder
	for i := 0; i < 64; i += 4 {
		if i > 0 {
			b.WriteByte('-')
		}
		b.WriteString(sha[i : i+4])
	}
	return b.String()
}

// FullFingerprint normalises a full certificate SHA-256 given by the user (hex, any case, with or without ':' or
// '-', e.g. the dashboard's grouped form); a shortened value is refused.
func FullFingerprint(s string) (string, error) {
	f := strings.ToLower(strings.NewReplacer("-", "", ":", "", " ", "").Replace(s))
	if len(f) != 64 || strings.Trim(f, "0123456789abcdef") != "" {
		return "", fmt.Errorf("--fingerprint: the full SHA-256 (64 hex digits) from the dashboard's Add device page")
	}
	return f, nil
}

// CheckPin refuses a discovered hub whose certificate differs from one the user already gave (--cert-sha256, a
// pairing payload's hubCertSha256): discovery never replaces a pin, it can only agree with it.
func CheckPin(given string, h Hub) error {
	if given == "" {
		return nil
	}
	g, err := FullFingerprint(given)
	if err != nil {
		return fmt.Errorf("--cert-sha256: %w", err)
	}
	if g != h.CertSHA256 {
		return fmt.Errorf("the discovered hub's certificate %s is not the one given (%s); refused", Fingerprint(h.CertSHA256), Fingerprint(g))
	}
	return nil
}

// Parse validates one answer: TXT v=1, a 64-hex fp, a port, at least one private address (RFC 1918 / ULA); pub
// must be an http(s) origin when present. ok is false for anything else (another service, a broken or hostile
// announcement); it is dropped, not an error.
func Parse(instance string, port int, addrs []netip.Addr, txt []string) (Hub, bool) {
	kv := map[string]string{}
	for _, t := range txt {
		if k, v, ok := strings.Cut(t, "="); ok {
			kv[strings.ToLower(k)] = v
		}
	}
	h := Hub{Instance: instance, Name: kv["name"], CertSHA256: strings.ToLower(kv["fp"]), Port: port, Version: kv["ver"], APITLS: kv["apitls"] == "1"}
	if kv["v"] != "1" || len(h.CertSHA256) != 64 || strings.Trim(h.CertSHA256, "0123456789abcdef") != "" || port < 1 || port > 65535 {
		return Hub{}, false
	}
	if h.Name == "" {
		h.Name = instance
	}
	if !SafeName(h.Name) || !SafeName(instance) || !SafeName(h.Version) || len(kv["pub"]) > 255 {
		return Hub{}, false // terminal escapes / bidi overrides could spoof the confirmation prompt
	}
	if p := kv["pub"]; p != "" {
		u, err := url.Parse(p)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil {
			return Hub{}, false
		}
		h.PublicURL = strings.TrimRight(u.Scheme+"://"+u.Host+u.EscapedPath(), "/")
	}
	if a, err := strconv.Atoi(kv["api"]); err == nil && a > 0 && a < 65536 {
		h.APIPort = a
	}
	for _, a := range addrs {
		a = a.Unmap()
		if a.IsPrivate() && !slices.Contains(h.Addrs, a) {
			h.Addrs = append(h.Addrs, a)
		}
	}
	if len(h.Addrs) == 0 {
		return Hub{}, false
	}
	return h, true
}

// LANEndpoints are the hub's LAN node endpoints, pinned to its announced certificate.
func (h Hub) LANEndpoints() []hub.Endpoint {
	var out []hub.Endpoint
	for _, a := range h.Addrs {
		out = append(out, hub.Endpoint{URL: "wss://" + net.JoinHostPort(a.String(), strconv.Itoa(h.Port)) + "/v1/nodes/connect", CertSHA256: h.CertSHA256})
	}
	return hub.CleanLAN(out)
}

// PairURL is where to pair with a discovered hub: its LAN listener on the first address, over TLS pinned to the
// announced certificate (CertSHA256), the fingerprint the user confirmed. The TXT pub URL and the plain-http main
// listener are never used for that: the announcement is unauthenticated, only the pin binds the confirmation to
// the connection.
func (h Hub) PairURL() string {
	if len(h.Addrs) == 0 {
		return ""
	}
	return "https://" + net.JoinHostPort(h.Addrs[0].String(), strconv.Itoa(h.Port))
}

// String is the hub as a terminal shows it: fingerprint and addresses first (what the user compares), then the
// (sanitised, Parse) name, then the claimed public URL.
func (h Hub) String() string {
	var as []string
	for _, a := range h.Addrs {
		as = append(as, a.String())
	}
	s := fmt.Sprintf("fingerprint %s  at %s\n     name %q", Fingerprint(h.CertSHA256), strings.Join(as, ", "), h.Name)
	if h.PublicURL != "" {
		s += fmt.Sprintf("  public URL %q", h.PublicURL)
	}
	return s
}

// MaxName caps names from announcements (bytes).
const MaxName = 63

// SafeName reports whether a name from an announcement may be shown: valid UTF-8, at most MaxName bytes, no
// control characters (C0, DEL, C1) and no bidirectional formatting characters that could reorder what a
// confirmation prompt shows.
func SafeName(s string) bool {
	if len(s) > MaxName || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		switch {
		case r < 0x20, r == 0x7f, r >= 0x80 && r <= 0x9f:
			return false
		case r == 0x061c, r == 0x200e, r == 0x200f, r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069:
			return false
		}
	}
	return true
}

// Browser browses for hubs for at most timeout.
type Browser func(ctx context.Context, timeout time.Duration) ([]Hub, error)

// MDNS is the Browser over the network (hashicorp/mdns, IPv4 and IPv6 multicast).
func MDNS(ctx context.Context, timeout time.Duration) ([]Hub, error) {
	ch := make(chan *mdns.ServiceEntry, 32)
	p := mdns.DefaultParams(ServiceType)
	p.Entries, p.Timeout, p.Logger = ch, timeout, log.New(io.Discard, "", 0)
	done := make(chan error, 1)
	go func() { done <- mdns.QueryContext(ctx, p); close(ch) }()
	var out []Hub
	for e := range ch {
		var addrs []netip.Addr
		for _, ip := range []net.IP{e.AddrV4, e.AddrV6} {
			if a, ok := netip.AddrFromSlice(ip); ok && ip != nil {
				addrs = append(addrs, a)
			}
		}
		inst := strings.TrimSuffix(e.Name, "."+ServiceType+".local.")
		if h, ok := Parse(unescape(inst), e.Port, addrs, e.InfoFields); ok {
			out = merge(out, h)
		}
	}
	return out, <-done
}

// merge folds answers for the same hub (several addresses arrive as separate entries).
func merge(l []Hub, h Hub) []Hub {
	for i := range l {
		if l[i].CertSHA256 == h.CertSHA256 && l[i].Port == h.Port {
			for _, a := range h.Addrs {
				if !slices.Contains(l[i].Addrs, a) {
					l[i].Addrs = append(l[i].Addrs, a)
				}
			}
			return l
		}
	}
	return append(l, h)
}

// unescape undoes DNS label escaping ("home\ hub" → "home hub").
func unescape(s string) string { return strings.ReplaceAll(s, `\`, "") }

// Endpoints adapts a Browser for hub.Link.Discover: every discovered hub's LAN endpoints (the link keeps only
// those pinned to a certificate it already knows).
func Endpoints(b Browser, timeout time.Duration) func(ctx context.Context) []hub.Endpoint {
	return func(ctx context.Context) []hub.Endpoint {
		hubs, _ := b(ctx, timeout)
		var out []hub.Endpoint
		for _, h := range hubs {
			out = append(out, h.LANEndpoints()...)
		}
		return out
	}
}
