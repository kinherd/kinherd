// SPDX-License-Identifier: Apache-2.0

package lan

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func addrs(ss ...string) []netip.Addr {
	var out []netip.Addr
	for _, s := range ss {
		out = append(out, netip.MustParseAddr(s))
	}
	return out
}

func TestDetectFiltersInterfaces(t *testing.T) {
	ifs := []Interface{
		{Name: "lo", Up: true, Loopback: true, Addrs: addrs("127.0.0.1", "::1")},
		{Name: "eth0", Up: true, Addrs: addrs("192.168.20.20", "fe80::1", "fd12:3456::20", "2001:db8::20", "169.254.3.4")},
		{Name: "wlan0", Up: true, Addrs: addrs("10.0.5.7")},
		{Name: "eth1", Up: false, Addrs: addrs("192.168.99.1")}, // down
		{Name: "docker0", Up: true, Addrs: addrs("172.17.0.1")},
		{Name: "docker_gwbridge", Up: true, Addrs: addrs("172.18.0.1")},
		{Name: "br-1a2b3c4d5e6f", Up: true, Addrs: addrs("172.20.0.1")},
		{Name: "veth12ab", Up: true, Addrs: addrs("fe80::2")},
		{Name: "tailscale0", Up: true, Addrs: addrs("100.101.102.103", "fd7a:115c:a1e0::1")},
		{Name: "wg0", Up: true, Addrs: addrs("10.66.0.1")},
		{Name: "virbr0", Up: true, Addrs: addrs("192.168.122.1")},
		{Name: "vmbr0", Up: true, Addrs: addrs("192.168.1.5")},        // Proxmox: the host's LAN bridge, kept
		{Name: "en0", Up: true, Addrs: addrs("::ffff:192.168.20.20")}, // duplicate after unmapping
		{Name: "pub0", Up: true, Addrs: addrs("203.0.113.9")},
	}
	got := Detect(ifs, false)
	want := addrs("192.168.20.20", "10.0.5.7", "192.168.1.5", "fd12:3456::20")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Detect = %v, want %v", got, want)
	}
	// in a container with host networking the host-only interfaces are visible: same answer
	if got := Detect(ifs, true); !reflect.DeepEqual(got, want) {
		t.Fatalf("host network container: %v", got)
	}
	// bridge/overlay networking: only the container's own interfaces, which the LAN cannot reach
	bridged := []Interface{{Name: "lo", Up: true, Loopback: true, Addrs: addrs("127.0.0.1")},
		{Name: "eth0", Up: true, Addrs: addrs("172.17.0.5")}, {Name: "eth1", Up: true, Addrs: addrs("10.0.1.9")}}
	if got := Detect(bridged, true); got != nil {
		t.Fatalf("bridged container: %v", got)
	}
	if got := Detect(bridged, false); len(got) != 2 { // the same interfaces on a bare host are real
		t.Fatalf("bare host: %v", got)
	}
}

func TestPrivate(t *testing.T) {
	for s, want := range map[string]bool{"10.1.2.3": true, "172.16.0.1": true, "172.32.0.1": false, "192.168.0.1": true, "100.64.0.1": false,
		"169.254.1.1": false, "127.0.0.1": false, "8.8.8.8": false, "fd00::1": true, "fc00::1": true, "fe80::1": false, "::1": false,
		"2001:db8::1": false, "::ffff:192.168.1.1": true} {
		if got := Private(netip.MustParseAddr(s)); got != want {
			t.Errorf("Private(%s) = %v", s, got)
		}
	}
}

func TestHostAddrs(t *testing.T) {
	res := func(_ context.Context, h string) ([]netip.Addr, error) {
		switch h {
		case "nas.lan":
			return addrs("192.168.1.10", "203.0.113.1", "fd00::10"), nil
		case "public.example":
			return addrs("203.0.113.2"), nil
		}
		return nil, errors.New("no such host")
	}
	got, bad := HostAddrs(context.Background(), []string{" 192.168.20.20 ", "192.168.20.21:9443", "[fd00::5]:8443", "nas.lan", "", "nope.lan",
		"public.example", "127.0.0.1", "fe80::1%eth0", "1.2.3.4:99999", "192.168.20.20"}, res)
	want := []HostAddr{{netip.MustParseAddr("192.168.20.20"), 0}, {netip.MustParseAddr("192.168.20.21"), 9443}, {netip.MustParseAddr("fd00::5"), 8443},
		{netip.MustParseAddr("192.168.1.10"), 0}, {netip.MustParseAddr("fd00::10"), 0}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("HostAddrs = %v", got)
	}
	if strings.Join(bad, " ") != "nope.lan public.example 127.0.0.1 fe80::1%eth0 1.2.3.4:99999" {
		t.Fatalf("bad = %q", bad)
	}
}

func TestURLs(t *testing.T) {
	host := []HostAddr{{netip.MustParseAddr("192.168.20.20"), 0}, {netip.MustParseAddr("192.168.20.21"), 9443}}
	got := URLs(host, addrs("192.168.20.20", "fd00::1", "10.0.0.2", "10.0.0.3"), 8443)
	want := []string{"wss://192.168.20.20:8443/v1/nodes/connect", "wss://192.168.20.21:9443/v1/nodes/connect",
		"wss://[fd00::1]:8443/v1/nodes/connect", "wss://10.0.0.2:8443/v1/nodes/connect"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("URLs = %v", got)
	}
	if URLs(nil, nil, 8443) != nil {
		t.Fatal("no addresses, no URLs")
	}
}

func TestListenFallsBackAndRemembers(t *testing.T) {
	dir := t.TempDir()
	pf := filepath.Join(dir, "lan-tls", "port")
	lo := addrs("127.0.0.1")
	// occupy a port and remember it: auto mode must move on to another one
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	_ = os.MkdirAll(filepath.Dir(pf), 0o700)
	_ = os.WriteFile(pf, []byte(strconv.Itoa(Port(busy))), 0o600)
	ln, err := Listen("", true, lo, false, pf)
	if err != nil {
		t.Fatal(err)
	}
	p := ln.Port()
	if p == Port(busy) || p == 0 {
		t.Fatalf("got the busy port %d", p)
	}
	b, _ := os.ReadFile(pf)
	if strings.TrimSpace(string(b)) != strconv.Itoa(p) {
		t.Fatalf("remembered %q, listening on %d", b, p)
	}
	ln.Close()
	// next start: the remembered port again
	ln2, err := Listen("", true, lo, false, pf)
	if err != nil {
		t.Fatal(err)
	}
	defer ln2.Close()
	if ln2.Port() != p {
		t.Fatalf("restart got %d, want the remembered %d", ln2.Port(), p)
	}
	// a fixed address does not fall back
	if _, err := Listen(fmt.Sprintf("127.0.0.1:%d", Port(busy)), false, nil, false, ""); err == nil {
		t.Fatal("fixed busy port accepted")
	}
}

func TestListenAutoBindsOnlyLANAddresses(t *testing.T) {
	ln, err := Listen("", true, addrs("127.0.0.1"), false, "")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if got := ln.Addrs(); len(got) != 1 || !strings.HasPrefix(got[0], "127.0.0.1:") {
		t.Fatalf("bound %v, want only the given address (never the wildcard)", got)
	}
	// nothing detected and not a bridge-networked container: no listener rather than a wildcard one
	if _, err := Listen("", true, nil, false, ""); err == nil {
		t.Fatal("auto mode without LAN addresses bound something")
	}
	w, err := Listen("", true, nil, true, "")
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if got := w.Addrs(); len(got) != 1 || !strings.HasPrefix(got[0], ":") {
		t.Fatalf("container wildcard: %v", got)
	}
	if err := w.AddAddrs(addrs("127.0.0.1")); err != nil || len(w.Addrs()) != 1 {
		t.Fatalf("a wildcard listener must not add sockets: %v %v", w.Addrs(), err)
	}
	// accept works through the merged listener
	go func() {
		c, err := net.Dial("tcp", ln.Addrs()[0])
		if err == nil {
			c.Close()
		}
	}()
	c, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
}

func TestAllowedPeers(t *testing.T) {
	for s, want := range map[string]bool{"192.168.100.78": true, "10.1.2.3": true, "172.20.0.4": true, "127.0.0.1": true, "::1": true,
		"fd00::7": true, "fe80::1": true, "169.254.9.9": true, "8.8.8.8": false, "203.0.113.5": false, "100.64.1.1": false, "2001:db8::1": false} {
		if got := Allowed(&net.TCPAddr{IP: net.ParseIP(s), Port: 1234}); got != want {
			t.Errorf("Allowed(%s) = %v", s, got)
		}
	}
	if Allowed(&net.UDPAddr{IP: net.ParseIP("10.0.0.1")}) {
		t.Error("non-TCP peer allowed")
	}
}

func TestAnnouncementTXT(t *testing.T) {
	a := Announcement{Name: "home.hub", CertSHA: strings.Repeat("ab", 32), PublicURL: "https://ai.example.com", Port: 8443, Version: "v1.2", APIPort: 8080}
	got := strings.Join(a.TXT(), " ")
	want := "v=1 name=home.hub id=abababababababab fp=" + strings.Repeat("ab", 32) + " pub=https://ai.example.com port=8443 api=8080 ver=v1.2"
	if got != want {
		t.Fatalf("TXT = %s", got)
	}
	for _, kv := range a.TXT() {
		for _, secret := range []string{"token", "key", "pepper", "code"} {
			if strings.HasPrefix(kv, secret) {
				t.Fatalf("TXT carries %q", kv)
			}
		}
	}
	if InstanceName("home.hub") != "home-hub" || InstanceName("  ") != "aigw-hub" || len(InstanceName(strings.Repeat("é", 40))) > 63 {
		t.Fatal("InstanceName")
	}
	if a.hostName() != "aigw-abababab.local." {
		t.Fatal(a.hostName())
	}
}

func TestFingerprintIsFull(t *testing.T) {
	sha := "3f2a9c1b77d0e415" + strings.Repeat("ab", 24)
	got := Fingerprint(sha)
	if strings.ReplaceAll(got, "-", "") != strings.ToUpper(sha) || strings.Count(got, "-") != 15 || !strings.HasPrefix(got, "3F2A-9C1B-77D0-E415-ABAB") {
		t.Fatalf("Fingerprint = %s", got)
	}
}

func TestDefaultRouteInterfacesAndPreference(t *testing.T) {
	table := "Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\n" +
		"ens18\t00000000\t0150A8C0\t0003\t0\t0\t0\t00000000\t0\t0\t0\n" +
		"ens18\t0050A8C0\t00000000\t0001\t0\t0\t0\t00FFFFFF\t0\t0\t0\n" +
		"ens19\t001EA8C0\t00000000\t0001\t0\t0\t0\t00FFFFFF\t0\t0\t0\n"
	if d := parseDefaultRoutes(table); len(d) != 1 || d[0] != "ens18" {
		t.Fatalf("defaults %v", d)
	}
	ifs := []Interface{
		{Name: "ens18", Up: true, Addrs: []netip.Addr{netip.MustParseAddr("192.168.20.20")}},
		{Name: "ens19", Up: true, Addrs: []netip.Addr{netip.MustParseAddr("192.168.50.20")}},
	}
	got := Detect(PreferDefault(ifs, []string{"ens18"}), false)
	if len(got) != 1 || got[0].String() != "192.168.20.20" {
		t.Fatalf("detected %v", got)
	}
	if got := Detect(PreferDefault(ifs, []string{"wlan0"}), false); len(got) != 2 {
		t.Fatalf("no default-route interface among ifs should keep all: %v", got)
	}
}

func TestAllowedBy(t *testing.T) {
	urls := []string{"wss://192.168.20.20:8443/v1/nodes/connect", "wss://192.168.50.20:8443/v1/nodes/connect", "wss://hub.lan:8443/v1/nodes/connect"}
	got := AllowedBy(urls, []netip.Prefix{netip.MustParsePrefix("192.168.20.0/24")})
	if len(got) != 2 || got[0] != urls[0] || got[1] != urls[2] {
		t.Fatalf("allowed %v", got)
	}
	if len(AllowedBy(urls, nil)) != 3 {
		t.Fatal("empty allow list must allow all")
	}
}
