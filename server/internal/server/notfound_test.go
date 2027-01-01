// SPDX-License-Identifier: Apache-2.0

package server

import (
	"regexp"
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/config"
)

const browserAccept = "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8"

// A browser gets a page (and the root a redirect); API clients keep the JSON 404.
func TestBrowserNotFound(t *testing.T) {
	for _, hosted := range []bool{false, true} {
		e := newEnv(t, func(c *config.Config) {
			c.Hosted = hosted
			c.BrandName = "Example <Cloud>"
		})
		want := "/admin"
		if hosted {
			want = "/account"
		}
		if r := e.do("GET", "/", "", nil, "Accept", browserAccept); r.status != 302 || r.header.Get("Location") != want {
			t.Fatalf("hosted=%v root: %d %q", hosted, r.status, r.header.Get("Location"))
		}
		r := e.do("GET", "/nope", "", nil, "Accept", browserAccept)
		body := string(r.body)
		if r.status != 404 || !strings.HasPrefix(r.header.Get("Content-Type"), "text/html") || !strings.Contains(body, "Example &lt;Cloud&gt;") {
			t.Fatalf("hosted=%v page: %d %s", hosted, r.status, body)
		}
		css := regexp.MustCompile(`href="(/account/static/account\.css\?v=[0-9a-f]{12})"`).FindStringSubmatch(body)
		if css == nil || e.do("GET", css[1], "", nil).status != 200 {
			t.Fatalf("hosted=%v stylesheet %v: %s", hosted, css, body)
		}
		if hosted && (strings.Contains(body, "/admin") || !strings.Contains(body, `href="/account"`)) {
			t.Fatalf("hosted page links: %s", body)
		}
		if !hosted && !strings.Contains(body, `href="/admin"`) {
			t.Fatalf("self-host page links: %s", body)
		}
		if csp := r.header.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") {
			t.Fatalf("csp %q", csp)
		}
		// API clients and API paths: JSON as before
		for _, c := range []struct{ path, accept string }{{"/", ""}, {"/nope", "application/json"}, {"/openai", browserAccept}} {
			r := e.do("GET", c.path, "", nil, "Accept", c.accept)
			if r.status != 404 || !strings.Contains(string(r.body), `"code":"not_found"`) {
				t.Fatalf("hosted=%v %s %q: %d %s", hosted, c.path, c.accept, r.status, r.body)
			}
		}
		if r := e.do("POST", "/nope", "", []byte("x"), "Accept", browserAccept); r.status != 404 || !strings.Contains(string(r.body), `"not_found"`) {
			t.Fatalf("POST: %d %s", r.status, r.body)
		}
	}
}
