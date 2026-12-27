// SPDX-License-Identifier: Apache-2.0

package clientip

import (
	"net/http/httptest"
	"net/netip"
	"testing"
)

// A reverse proxy on the LAN (10.0.0.0/8) and a second internal proxy are trusted.
var trusted = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("172.16.0.5/32"), netip.MustParsePrefix("2001:db8::/32")}

func cfNets() []netip.Prefix {
	var out []netip.Prefix
	for _, p := range CloudflarePrefixes {
		out = append(out, netip.MustParsePrefix(p))
	}
	return out
}

func TestResolve(t *testing.T) {
	cases := []struct {
		name, remote, xff, cfip, proto string
		cf                             bool
		want                           string
		https, proxy                   bool
	}{
		{name: "no trusted proxy: peer address, headers ignored", remote: "203.0.113.9:5555", xff: "1.2.3.4", cfip: "5.6.7.8", proto: "https", cf: true, want: "203.0.113.9"},
		{name: "genuine Cloudflare hop: CF header honoured", remote: "10.1.2.3:80", xff: "198.51.100.7, 162.158.1.20", cfip: "198.51.100.7", proto: "https", cf: true, want: "198.51.100.7", https: true, proxy: true},
		{name: "Cloudflare IPv6 hop: CF header honoured", remote: "10.1.2.3:80", xff: "2606:4700::1", cfip: "2001:db9::77", cf: true, want: "2001:db9::77", proxy: true},
		{name: "spoofed CF header from LAN client via the proxy: ignored", remote: "10.1.2.3:80", xff: "192.168.100.50", cfip: "8.8.8.8", cf: true, want: "192.168.100.50", proxy: true},
		{name: "spoofed CF header, client also fakes a left XFF entry", remote: "10.1.2.3:80", xff: "162.158.1.20, 192.168.100.50", cfip: "8.8.8.8", cf: true, want: "192.168.100.50", proxy: true},
		{name: "CF disabled: Cloudflare hop is the client", remote: "10.1.2.3:80", xff: "198.51.100.7, 162.158.1.20", cfip: "198.51.100.7", cf: false, want: "162.158.1.20", proxy: true},
		{name: "spoofed left XFF entry skipped", remote: "10.1.2.3:80", xff: "6.6.6.6, 198.51.100.7, 10.9.9.9", want: "198.51.100.7", proxy: true},
		{name: "all trusted -> leftmost", remote: "10.1.2.3:80", xff: "10.0.0.7, 172.16.0.5", want: "10.0.0.7", proxy: true},
		{name: "no XFF -> peer", remote: "10.1.2.3:80", cfip: "8.8.8.8", cf: true, want: "10.1.2.3", proxy: true},
		{name: "garbage hop stops walk", remote: "10.1.2.3:80", xff: "1.1.1.1, garbage, 10.0.0.2", want: "10.0.0.2", proxy: true},
		{name: "invalid CF header falls back to hop", remote: "10.1.2.3:80", xff: "162.158.1.20", cfip: "nope", cf: true, want: "162.158.1.20", proxy: true},
		{name: "ipv6 trusted peer", remote: "[2001:db8::1]:443", xff: "2001:db9::5", proto: "http", want: "2001:db9::5", proxy: true},
		{name: "mapped v4 peer", remote: "[::ffff:10.0.0.3]:80", xff: "192.0.2.1", want: "192.0.2.1", proxy: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/", nil)
			r.RemoteAddr = c.remote
			if c.xff != "" {
				r.Header.Set("X-Forwarded-For", c.xff)
			}
			if c.cfip != "" {
				r.Header.Set("CF-Connecting-IP", c.cfip)
			}
			if c.proto != "" {
				r.Header.Set("X-Forwarded-Proto", c.proto)
			}
			var cf []netip.Prefix
			if c.cf {
				cf = cfNets()
			}
			got := New(trusted, cf).Resolve(r)
			if got.IP != c.want || got.HTTPS != c.https || got.Proxy != c.proxy {
				t.Fatalf("got %+v, want ip=%s https=%v proxy=%v", got, c.want, c.https, c.proxy)
			}
		})
	}
}

func TestMultipleXFFHeaders(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "10.0.0.1:1"
	r.Header.Add("X-Forwarded-For", "198.51.100.1")
	r.Header.Add("X-Forwarded-For", "10.0.0.9")
	if got := New(trusted, nil).Resolve(r).IP; got != "198.51.100.1" {
		t.Fatalf("got %s", got)
	}
}

// LAN: the client → hub half of a local path (docs/SERVER.md, "Local only").
func TestLAN(t *testing.T) {
	r := New(trusted, cfNets())
	cases := []struct {
		name, remote, xff string
		hdr               map[string]string
		lan, cf           bool
	}{
		{name: "LAN client straight to the hub", remote: "192.168.100.78:5555", lan: true},
		{name: "loopback", remote: "127.0.0.1:5555", lan: true},
		{name: "IPv6 ULA", remote: "[fd00::5]:5555", lan: true},
		{name: "link-local", remote: "[fe80::1]:5555", lan: true},
		{name: "LAN client via the proxy", remote: "10.1.2.3:80", xff: "192.168.100.78", lan: true},
		{name: "public client via the proxy", remote: "10.1.2.3:80", xff: "198.51.100.7"},
		{name: "via Cloudflare", remote: "10.1.2.3:80", xff: "198.51.100.7, 162.158.1.20", hdr: map[string]string{"CF-Connecting-IP": "198.51.100.7"}, cf: true},
		{name: "Cloudflare edge hop, CF-Connecting-IP claims a LAN address", remote: "10.1.2.3:80", xff: "162.158.1.20", hdr: map[string]string{"CF-Connecting-IP": "192.168.100.78"}, cf: true},
		{name: "cloudflared on the LAN (private peer, CF headers)", remote: "192.168.50.9:5555", hdr: map[string]string{"CF-Ray": "8a-AMS", "CF-Connecting-IP": "198.51.100.7"}, cf: true},
		{name: "Cdn-Loop cloudflare", remote: "192.168.50.9:5555", hdr: map[string]string{"Cdn-Loop": "cloudflare"}, cf: true},
		{name: "CGNAT is not LAN", remote: "100.64.1.2:5555"},
		{name: "public peer", remote: "203.0.113.9:5555"},
		{name: "untrusted Cloudflare peer", remote: "162.158.1.20:5555", cf: true},
	}
	for _, c := range cases {
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = c.remote
		if c.xff != "" {
			req.Header.Set("X-Forwarded-For", c.xff)
		}
		for k, v := range c.hdr {
			req.Header.Set(k, v)
		}
		got := r.Resolve(req)
		if got.LAN != c.lan || got.Cloudflare != c.cf {
			t.Errorf("%s: LAN=%v Cloudflare=%v, want %v %v (%+v)", c.name, got.LAN, got.Cloudflare, c.lan, c.cf, got)
		}
	}
	for s, want := range map[string]bool{"192.168.1.2": true, "[fd12::1]": true, "fe80::1%eth0": true, "8.8.8.8": false, "phone.local": false, "100.64.0.1": false} {
		if PrivateHost(s) != want {
			t.Errorf("PrivateHost(%q) != %v", s, want)
		}
	}
}

func TestTruncate(t *testing.T) {
	for in, want := range map[string]string{
		"203.0.113.77":         "203.0.113.0/24",
		"::ffff:198.51.100.9":  "198.51.100.0/24",
		"2001:db8:1:2:3:4:5:6": "2001:db8:1::/48",
		"fe80::1%eth0":         "fe80::/48",
		"not an address":       "",
		"":                     "",
	} {
		if got := Truncate(in); got != want {
			t.Errorf("Truncate(%q) = %q, want %q", in, got, want)
		}
	}
}
