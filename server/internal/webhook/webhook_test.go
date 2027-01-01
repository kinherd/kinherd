// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

func TestValidate(t *testing.T) {
	for _, u := range []string{"http://1.1.1.1/x", "https://127.0.0.1/x", "https://localhost/x", "https://10.1.2.3/x", "https://[::1]/x",
		"https://169.254.169.254/latest", "https://user:pw@1.1.1.1/x", "https://[fd00::1]/", "https://[::ffff:10.0.0.1]/", "https://[2002:a00:1::1%25x]/", "https://100.64.0.1/",
		"https://hub.internal/x", "https://hub.internal./x", "https://router/x", "ftp://1.1.1.1/x", "/relative", "https://1.1.1.1/" + strings.Repeat("x", 2048)} {
		if Validate(context.Background(), u, false) == nil {
			t.Errorf("%.60s accepted", u)
		}
	}
	for u, private := range map[string]bool{"https://1.1.1.1/hook": false, "http://127.0.0.1:8080/hook": true} {
		if err := Validate(context.Background(), u, private); err != nil {
			t.Errorf("%s refused: %v", u, err)
		}
	}
}

func TestPublicAddr(t *testing.T) {
	for a, want := range map[string]bool{"8.8.8.8": true, "2606:4700::1111": true, "::ffff:10.0.0.1": false, "192.168.1.1": false, "0.0.0.0": false,
		"100.64.0.1": false, "224.0.0.1": false, "fe80::1": false, "64:ff9b::a00:1": false,
		// IPv6 that stands for or holds an IPv4 address, and the old private range
		"64:ff9b:1::a00:1": false, "2002:a00:1::1": false, "2001:0:a00:1::1": false, "::10.0.0.1": false, "fec0::1": false,
		// a zone changes nothing
		"64:ff9b::a00:1%x": false, "64:ff9b:1::a00:1%x": false, "2002:a00:1::1%x": false, "2001:0:a00:1::1%x": false, "::10.0.0.1%x": false,
		"fec0::1%x": false, "2001:4860:4860::8888%x": true,
		// next to those ranges: ordinary public addresses
		"2001:4860:4860::8888": true, "2001:1::1": true, "2003::1": true, "2a00:1450:4001::1": true} {
		if PublicAddr(netip.MustParseAddr(a)) != want {
			t.Errorf("PublicAddr(%s) != %v", a, want)
		}
	}
}

// The client checks the address at connect time too (a name that resolves differently later), follows no redirect, and
// its errors can be logged without the secret path of the URL.
func TestClient(t *testing.T) {
	srv := httptest.NewServer(http.RedirectHandler("/elsewhere", http.StatusFound))
	defer srv.Close()
	u := srv.URL + "/secret-path"
	_, err := Client(false).Get(u)
	if err == nil {
		t.Fatal("reached 127.0.0.1")
	}
	if s := ErrString(err); s == "" || strings.Contains(s, "secret-path") || ErrString(nil) != "" {
		t.Errorf("error text %q", s)
	}
	res, err := Client(true).Get(u)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusFound || HostOf(u) != strings.TrimPrefix(srv.URL, "http://") {
		t.Errorf("status %d, host %q", res.StatusCode, HostOf(u))
	}
}
