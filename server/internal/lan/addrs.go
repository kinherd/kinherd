// SPDX-License-Identifier: Apache-2.0

// Package lan makes the hub's LAN endpoint zero-config (docs/NODE_PROTOCOL.md "LAN-first"): it finds the
// addresses nodes on the local network can dial, binds the TLS LAN listener with a port fallback, and announces
// the hub over mDNS/DNS-SD as _aigw._tcp.
package lan

import (
	"context"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
)

// Interface is one network interface as Detect sees it (net.Interfaces in production, fakes in tests).
type Interface struct {
	Name     string
	Up       bool
	Loopback bool
	Addrs    []netip.Addr
}

// SystemInterfaces lists this network namespace's interfaces.
func SystemInterfaces() ([]Interface, error) {
	ifs, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	out := make([]Interface, 0, len(ifs))
	for _, ifi := range ifs {
		x := Interface{Name: ifi.Name, Up: ifi.Flags&net.FlagUp != 0, Loopback: ifi.Flags&net.FlagLoopback != 0}
		as, _ := ifi.Addrs()
		for _, a := range as {
			if p, err := netip.ParsePrefix(a.String()); err == nil {
				x.Addrs = append(x.Addrs, p.Addr().Unmap())
			}
		}
		out = append(out, x)
	}
	return out, nil
}

// virtualPrefixes are interface names of container, VM and overlay plumbing: their (RFC 1918) addresses are not
// reachable from other machines on the LAN. VPN tunnels are skipped too: a node dials the LAN list in order and a
// tunnel address would only cost it a timeout.
var virtualPrefixes = []string{"docker", "br-", "veth", "virbr", "vnet", "vboxnet", "vmnet", "cni", "flannel", "cali", "weave",
	"vxlan", "kube", "cilium", "lxc", "lxd", "podman", "tun", "tap", "wg", "utun", "tailscale", "zt", "ipsec", "ppp", "dummy",
	"bridge", "awdl", "llw", "anpi", "ap", "gif", "stf", "ham"}

// Virtual reports whether an interface name belongs to container/VM/VPN plumbing.
func Virtual(name string) bool {
	n := strings.ToLower(name)
	for _, p := range virtualPrefixes {
		if strings.HasPrefix(n, p) {
			return true
		}
	}
	return false
}

// hostOnly are interfaces that exist only in a host's own network namespace: seeing one inside a container means
// it runs with host networking.
func hostOnly(name string) bool {
	n := strings.ToLower(name)
	return n == "docker0" || n == "docker_gwbridge" || strings.HasPrefix(n, "br-") || strings.HasPrefix(n, "veth") || strings.HasPrefix(n, "cni") ||
		strings.HasPrefix(n, "podman")
}

// Private reports whether a is a LAN address a node may dial: IPv4 RFC 1918 or IPv6 ULA (fc00::/7). Link-local
// addresses are left out (169.254/16 is no stable LAN address, fe80::/10 needs a zone that only means something on
// the hub itself), as are loopback, CGNAT (100.64/10, VPN overlays such as Tailscale) and public addresses (they
// reach the hub through the public URL anyway).
func Private(a netip.Addr) bool {
	a = a.Unmap()
	if a.Is4() {
		return a.IsPrivate()
	}
	return a.Is6() && a.IsPrivate() // fc00::/7
}

// Detect picks the LAN addresses to advertise from a list of interfaces: private addresses (Private) of interfaces
// that are up, not loopback and not container/VM/VPN plumbing (Virtual). IPv4 comes first, then IPv6 ULA; each in
// interface order. inContainer marks a process inside a container: without host networking (no host-only
// interface such as docker0 visible) its addresses are the container's own, which the LAN cannot reach, so Detect
// returns none (the hub then needs AIGW_HOST_ADDRS, see HostAddrs, or host networking).
func Detect(ifs []Interface, inContainer bool) []netip.Addr {
	if inContainer && !slices.ContainsFunc(ifs, func(i Interface) bool { return hostOnly(i.Name) }) {
		return nil
	}
	var v4, v6 []netip.Addr
	for _, ifi := range ifs {
		if !ifi.Up || ifi.Loopback || Virtual(ifi.Name) {
			continue
		}
		for _, a := range ifi.Addrs {
			a = a.Unmap()
			if !Private(a) {
				continue
			}
			if a.Is4() && !slices.Contains(v4, a) {
				v4 = append(v4, a)
			} else if a.Is6() && !slices.Contains(v6, a) {
				v6 = append(v6, a)
			}
		}
	}
	return append(v4, v6...)
}

// InContainer reports whether this process runs in a Docker or Podman container.
func InContainer() bool {
	for _, f := range []string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := os.Stat(f); err == nil {
			return true
		}
	}
	return false
}

// HostAddr is an address nodes should dial, with the port when it differs from the LAN listener's (a published
// port that maps to another container port).
type HostAddr struct {
	Addr netip.Addr
	Port int // 0 = the LAN listener's port
}

// Resolver looks up a host name (net.DefaultResolver.LookupNetIP in production).
type Resolver func(ctx context.Context, host string) ([]netip.Addr, error)

// HostAddrs reads AIGW_HOST_ADDRS entries: IP addresses or host names, each optionally with ":port"
// ("192.168.1.10", "192.168.1.10:8443", "[fd00::10]:8443", "nas.lan"). Host names are resolved and only their
// private addresses kept (a name that resolves to the container itself or a public address is useless to LAN
// nodes); IP addresses are taken as given (the operator said so). Unparseable entries are skipped and returned in
// bad so the caller can log them.
func HostAddrs(ctx context.Context, entries []string, resolve Resolver) (out []HostAddr, bad []string) {
	add := func(h HostAddr) {
		if !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	for _, e := range entries {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		host, port := e, 0
		if h, p, err := net.SplitHostPort(e); err == nil {
			n, err := strconv.Atoi(p)
			if err != nil || n < 1 || n > 65535 {
				bad = append(bad, e)
				continue
			}
			host, port = h, n
		}
		host = strings.Trim(host, "[]")
		if a, err := netip.ParseAddr(host); err == nil {
			if a.Zone() != "" || a.IsUnspecified() || a.IsLoopback() {
				bad = append(bad, e)
				continue
			}
			add(HostAddr{a.Unmap(), port})
			continue
		}
		if resolve == nil || strings.ContainsAny(host, "/:@ ") {
			bad = append(bad, e)
			continue
		}
		as, err := resolve(ctx, host)
		if err != nil {
			bad = append(bad, e)
			continue
		}
		n := 0
		for _, a := range as {
			if Private(a) {
				add(HostAddr{a.Unmap(), port})
				n++
			}
		}
		if n == 0 {
			bad = append(bad, e)
		}
	}
	return out, bad
}

// MaxEndpoints is how many LAN endpoints the hub advertises (nodes keep at most 4).
const MaxEndpoints = 4

// URLs builds the advertised wss:// URLs: the explicit host addresses first, then the detected ones, each with
// the LAN listener's port unless the entry has its own; duplicates dropped, at most MaxEndpoints.
func URLs(host []HostAddr, detected []netip.Addr, port int) []string {
	var out []string
	add := func(a netip.Addr, p int) {
		if p == 0 {
			p = port
		}
		u := "wss://" + net.JoinHostPort(a.String(), strconv.Itoa(p)) + "/v1/nodes/connect"
		if len(out) < MaxEndpoints && !slices.Contains(out, u) {
			out = append(out, u)
		}
	}
	for _, h := range host {
		add(h.Addr, h.Port)
	}
	for _, a := range detected {
		add(a, 0)
	}
	return out
}

// Fingerprint is how people compare a certificate SHA-256: all 64 hex digits, upper case, in 16 groups of four
// ("3F2A-9C1B-…"). The dashboard, the pairing screens and the CLI show the same full value: a shorter form could be
// matched by a certificate ground for it.
func Fingerprint(sha string) string {
	sha = strings.ToUpper(strings.NewReplacer(":", "", "-", "").Replace(sha))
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

// DefaultRouteInterfaces returns the interfaces that carry an IPv4 default route, from /proc/net/route (Linux);
// nil elsewhere or when there is none.
func DefaultRouteInterfaces() []string {
	b, err := os.ReadFile("/proc/net/route")
	if err != nil {
		return nil
	}
	return parseDefaultRoutes(string(b))
}

func parseDefaultRoutes(table string) []string {
	var out []string
	for i, line := range strings.Split(table, "\n") {
		f := strings.Fields(line)
		if i == 0 || len(f) < 8 {
			continue
		}
		// Iface Destination Gateway Flags RefCnt Use Metric Mask: a default route has destination and mask 0.
		if f[1] == "00000000" && f[7] == "00000000" && !slices.Contains(out, f[0]) {
			out = append(out, f[0])
		}
	}
	return out
}

// PreferDefault keeps only the interfaces that carry a default route when at least one of them is among ifs: on
// a machine with several LAN interfaces (one VM in two VLANs), the others are usually reachable only from their
// own subnet (asymmetric routing), so other subnets' nodes would waste a connection attempt on them. Without a
// default-route interface in ifs, ifs is returned unchanged.
func PreferDefault(ifs []Interface, defaults []string) []Interface {
	var keep []Interface
	for _, i := range ifs {
		if slices.Contains(defaults, i.Name) {
			keep = append(keep, i)
		}
	}
	if len(keep) == 0 {
		return ifs
	}
	return keep
}

// AllowedBy filters advertised endpoint URLs by an allow list of prefixes (lan.advertise / AIGW_LAN_ADVERTISE);
// an empty list allows everything. URLs whose host is not an IP address are kept (the operator named them).
func AllowedBy(urls []string, allow []netip.Prefix) []string {
	if len(allow) == 0 {
		return urls
	}
	var out []string
	for _, u := range urls {
		host := u
		if i := strings.Index(host, "://"); i >= 0 {
			host = host[i+3:]
		}
		if i := strings.IndexByte(host, '/'); i >= 0 {
			host = host[:i]
		}
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		a, err := netip.ParseAddr(strings.Trim(host, "[]"))
		if err != nil {
			out = append(out, u)
			continue
		}
		for _, p := range allow {
			if p.Contains(a.Unmap()) {
				out = append(out, u)
				break
			}
		}
	}
	return out
}
