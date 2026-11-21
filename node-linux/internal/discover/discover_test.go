// SPDX-License-Identifier: Apache-2.0

package discover

import (
	"context"
	"net/netip"
	"strings"
	"testing"
	"time"
)

var fp = strings.Repeat("3f", 32)

func addrs(ss ...string) []netip.Addr {
	var out []netip.Addr
	for _, s := range ss {
		out = append(out, netip.MustParseAddr(s))
	}
	return out
}

func TestParse(t *testing.T) {
	txt := []string{"v=1", "name=home-hub", "id=" + fp[:16], "fp=" + strings.ToUpper(fp), "pub=https://ai.example.com/", "port=8443", "api=8080", "ver=v1"}
	h, ok := Parse("home-hub", 8443, addrs("192.168.20.20", "203.0.113.5", "fd00::20", "fe80::1"), txt)
	if !ok || h.Name != "home-hub" || h.CertSHA256 != fp || h.PublicURL != "https://ai.example.com" || h.APIPort != 8080 || len(h.Addrs) != 2 {
		t.Fatalf("parse %+v %v", h, ok)
	}
	if eps := h.LANEndpoints(); len(eps) != 2 || eps[0].URL != "wss://192.168.20.20:8443/v1/nodes/connect" || eps[1].URL != "wss://[fd00::20]:8443/v1/nodes/connect" || eps[0].CertSHA256 != fp {
		t.Fatalf("endpoints %+v", eps)
	}
	// pairing goes to the pinned LAN listener, never to the unauthenticated TXT pub URL or plain http
	if h.PairURL() != "https://192.168.20.20:8443" {
		t.Fatal(h.PairURL())
	}
	if !strings.Contains(h.String(), strings.TrimSuffix(strings.Repeat("3F3F-", 16), "-")) {
		t.Fatal(h.String()) // the full fingerprint, never a prefix
	}
	for name, bad := range map[string][]string{
		"no version": {"name=x", "fp=" + fp},
		"short fp":   {"v=1", "fp=abc"},
		"no fp":      {"v=1", "name=x"},
		"ftp pub":    {"v=1", "fp=" + fp, "pub=ftp://x"},
		"user pub":   {"v=1", "fp=" + fp, "pub=https://u:p@x"},
	} {
		if _, ok := Parse("x", 8443, addrs("192.168.1.2"), bad); ok {
			t.Errorf("%s accepted", name)
		}
	}
	if _, ok := Parse("x", 8443, addrs("203.0.113.5"), txt); ok {
		t.Error("public-only addresses accepted")
	}
	if _, ok := Parse("x", 0, addrs("192.168.1.2"), txt); ok {
		t.Error("port 0 accepted")
	}
}

func TestEndpointsAdapter(t *testing.T) {
	b := func(context.Context, time.Duration) ([]Hub, error) {
		h, _ := Parse("a", 8443, addrs("10.0.0.2"), []string{"v=1", "fp=" + fp})
		return []Hub{h}, nil
	}
	eps := Endpoints(b, time.Second)(context.Background())
	if len(eps) != 1 || eps[0].URL != "wss://10.0.0.2:8443/v1/nodes/connect" || eps[0].CertSHA256 != fp {
		t.Fatalf("%+v", eps)
	}
	if got := merge([]Hub{{CertSHA256: fp, Port: 1, Addrs: addrs("10.0.0.1")}}, Hub{CertSHA256: fp, Port: 1, Addrs: addrs("10.0.0.2")}); len(got) != 1 || len(got[0].Addrs) != 2 {
		t.Fatalf("merge %+v", got)
	}
}

func TestHostileNamesDropped(t *testing.T) {
	base := []string{"v=1", "fp=" + fp}
	for _, name := range []string{"evil\x1b[2K\rhome-hub", "a\u202ebuh-emoh", "x\u2066y", "tab\tname", "c1\u0085", "del\x7f", strings.Repeat("a", 64), "bad\xffutf8"} {
		if _, ok := Parse("ok", 8443, addrs("192.168.1.2"), append(base, "name="+name)); ok {
			t.Errorf("name %q accepted", name)
		}
		if _, ok := Parse(name, 8443, addrs("192.168.1.2"), base); ok {
			t.Errorf("instance %q accepted", name)
		}
	}
	if h, ok := Parse("Küche Hub", 8443, addrs("192.168.1.2"), base); !ok || h.Name != "Küche Hub" {
		t.Fatal("a plain non-ASCII name was refused")
	}
	h, _ := Parse("home", 8443, addrs("192.168.1.2"), base)
	if s := h.String(); !strings.HasPrefix(s, "fingerprint "+Fingerprint(fp)+"  at 192.168.1.2") {
		t.Fatalf("the fingerprint and address must come first: %q", s)
	}
}

func TestFullFingerprint(t *testing.T) {
	if f, err := FullFingerprint(strings.ToUpper(fp[:2]) + ":" + fp[2:]); err != nil || f != fp {
		t.Fatalf("%q %v", f, err)
	}
	if f, err := FullFingerprint(Fingerprint(fp)); err != nil || f != fp { // the dashboard's grouped form
		t.Fatalf("grouped: %q %v", f, err)
	}
	for _, bad := range []string{"3F3F-3F3F-3F3F-3F3F", fp[:63], fp + "0", strings.Repeat("zz", 32)} {
		if _, err := FullFingerprint(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestCheckPin(t *testing.T) {
	h, _ := Parse("a", 8443, addrs("10.0.0.2"), []string{"v=1", "fp=" + fp})
	if CheckPin("", h) != nil || CheckPin(strings.ToUpper(fp), h) != nil || CheckPin(Fingerprint(fp), h) != nil {
		t.Fatal("a matching or absent pin refused")
	}
	if CheckPin(strings.Repeat("ab", 32), h) == nil {
		t.Fatal("discovery replaced a pin the user gave")
	}
	if CheckPin(fp[:16], h) == nil {
		t.Fatal("a short pin accepted")
	}
}
