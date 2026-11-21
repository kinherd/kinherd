// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/config"
)

// siteFixture writes a small built site (as website/dist looks) into dir.
func siteFixture(t *testing.T, dir, tag string) {
	t.Helper()
	files := map[string]string{
		"index.html":                "<h1>home " + tag + "</h1>",
		"about/index.html":          "<h1>about</h1>",
		"404.html":                  "<h1>not here</h1>",
		"robots.txt":                "User-agent: *",
		"_astro/app.abc123.js":      "console.log('plain')",
		"_astro/app.abc123.js.gz":   "GZ",
		"_astro/app.abc123.js.br":   "BR",
		"ort/ort.wasm":              "\x00asm",
		"og/home.png":               "PNG",
		"healthz.json":              `{"ok":true,"name":"ai-website","commit":"` + tag + `"}`,
		".well-known/security.txt":  "Contact: https://ai.example.org/waitlist/",
		".site-csp.txt":             "default-src 'self'; script-src 'self' 'sha256-" + tag + "'\n",
		".env":                      "SECRET=1",
		"docs/getting-started.html": "<h1>flat</h1>",
	}
	for n, c := range files {
		p := filepath.Join(dir, n)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// siteEnv is a hub serving a site from <base>/current, a symlink to <base>/releases/a (as deploy.sh --hub lays it out).
func siteEnv(t *testing.T) (*env, string) {
	base := t.TempDir()
	rel := filepath.Join(base, "releases", "a")
	siteFixture(t, rel, "a")
	if err := os.Symlink(filepath.Join("releases", "a"), filepath.Join(base, "current")); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(base, "secret.txt")
	os.WriteFile(outside, []byte("TOP SECRET"), 0o644)
	if err := os.Symlink(outside, filepath.Join(rel, "leak.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../secret.txt", filepath.Join(rel, "leak2.txt")); err != nil {
		t.Fatal(err)
	}
	e := newEnv(t, func(c *config.Config) { c.Web.SiteDir = filepath.Join(base, "current") })
	return e, base
}

func isJSONErr(r resp) bool {
	var v struct {
		Error struct{ Code, Message string } `json:"error"`
	}
	return json.Unmarshal(r.body, &v) == nil && v.Error.Message != ""
}

func TestSiteServesPages(t *testing.T) {
	e, _ := siteEnv(t)
	r := e.do("GET", "/", "", nil)
	if r.status != 200 || string(r.body) != "<h1>home a</h1>" || r.header.Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("/: %d %q %v", r.status, r.body, r.header)
	}
	h := r.header
	want := map[string]string{
		"Content-Security-Policy":      "default-src 'self'; script-src 'self' 'sha256-a'",
		"X-Content-Type-Options":       "nosniff",
		"X-Frame-Options":              "DENY",
		"Referrer-Policy":              "strict-origin-when-cross-origin",
		"Cross-Origin-Opener-Policy":   "same-origin",
		"Cross-Origin-Resource-Policy": "same-origin",
		"Cache-Control":                "public, max-age=0, must-revalidate",
	}
	for k, v := range want {
		if h.Get(k) != v {
			t.Errorf("%s = %q, want %q", k, h.Get(k), v)
		}
	}
	if !strings.Contains(h.Get("Permissions-Policy"), "camera=()") {
		t.Errorf("Permissions-Policy: %q", h.Get("Permissions-Policy"))
	}
	for _, p := range []string{"/about/", "/about", "/about/index.html"} {
		if r := e.do("GET", p, "", nil); r.status != 200 || string(r.body) != "<h1>about</h1>" {
			t.Errorf("%s: %d %q", p, r.status, r.body)
		}
	}
	if r := e.do("GET", "/docs/getting-started", "", nil); r.status != 200 || string(r.body) != "<h1>flat</h1>" {
		t.Errorf("<path>.html: %d %q", r.status, r.body)
	}
	if r := e.do("GET", "/robots.txt", "", nil); r.status != 200 || r.header.Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Errorf("robots: %d %v", r.status, r.header)
	}
	if r := e.do("GET", "/.well-known/security.txt", "", nil); r.status != 200 {
		t.Errorf("security.txt: %d", r.status)
	}
	if r := e.do("GET", "/healthz.json", "", nil); r.status != 200 || !strings.Contains(string(r.body), `"commit":"a"`) {
		t.Errorf("site healthz.json: %d %s", r.status, r.body)
	}
	// HEAD: headers, no body
	if r := e.do("HEAD", "/about/", "", nil); r.status != 200 || len(r.body) != 0 || r.header.Get("Content-Length") != "14" {
		t.Errorf("HEAD: %d %q %v", r.status, r.body, r.header)
	}
	// conditional
	if r2 := e.do("GET", "/", "", nil, "If-Modified-Since", r.header.Get("Last-Modified")); r2.status != 304 {
		t.Errorf("If-Modified-Since: %d", r2.status)
	}
}

func TestSiteCachingAndCompression(t *testing.T) {
	e, _ := siteEnv(t)
	js := "/_astro/app.abc123.js"
	cases := []struct{ ae, body, enc string }{
		{"", "console.log('plain')", ""},
		{"gzip, deflate", "GZ", "gzip"},
		{"gzip, br", "BR", "br"},
		{"br;q=0, gzip;q=0.5", "GZ", "gzip"},
		{"br;q=0,gzip;q=0", "console.log('plain')", ""},
	}
	for _, c := range cases {
		r := e.do("GET", js, "", nil, "Accept-Encoding", c.ae)
		if r.status != 200 || string(r.body) != c.body || r.header.Get("Content-Encoding") != c.enc {
			t.Errorf("AE %q: %d %q enc=%q", c.ae, r.status, r.body, r.header.Get("Content-Encoding"))
		}
		if r.header.Get("Vary") != "Accept-Encoding" || r.header.Get("Content-Type") != "text/javascript; charset=utf-8" {
			t.Errorf("AE %q: headers %v", c.ae, r.header)
		}
		if r.header.Get("Cache-Control") != "public, max-age=31536000, immutable" {
			t.Errorf("_astro cache: %q", r.header.Get("Cache-Control"))
		}
	}
	if r := e.do("GET", "/ort/ort.wasm", "", nil); r.header.Get("Cache-Control") != "public, max-age=604800" || r.header.Get("Content-Type") != "application/wasm" || r.header.Get("Vary") != "" {
		t.Errorf("ort: %v", r.header)
	}
	if r := e.do("GET", "/og/home.png", "", nil); r.header.Get("Cache-Control") != "public, max-age=86400" {
		t.Errorf("og: %v", r.header)
	}
}

func TestSiteNotFoundAndRefusals(t *testing.T) {
	e, _ := siteEnv(t)
	for _, p := range []string{"/nope", "/nope/", "/_astro/", "/ort", "/.env", "/.site-csp.txt", "/about/.env", "/.well-known/",
		"/leak.txt", "/leak2.txt", "/%2e%2e/secret.txt", "/about/..%2f..%2fsecret.txt", "/a%5c..%5csecret.txt"} {
		r := e.do("GET", p, "", nil)
		if r.status != 404 || strings.Contains(string(r.body), "SECRET") {
			t.Errorf("%s: %d %q", p, r.status, r.body)
			continue
		}
		if r.status == 404 && string(r.body) != "<h1>not here</h1>" {
			t.Errorf("%s: not the 404 page: %q", p, r.body)
		}
		if r.header.Get("Cache-Control") != "no-store" || r.header.Get("Content-Security-Policy") == "" {
			t.Errorf("%s: 404 headers %v", p, r.header)
		}
	}
	// ServeMux cleans dot segments with a redirect before the site sees them (and /.env is 404 above)
	if r := e.do("GET", "/.well-known/../.env", "", nil); r.status/100 != 3 || r.header.Get("Location") != "/.env" {
		t.Errorf("dot segments: %d %v", r.status, r.header)
	}
	if r := e.do("HEAD", "/nope", "", nil); r.status != 404 || len(r.body) != 0 {
		t.Errorf("HEAD 404: %d %q", r.status, r.body)
	}
	for _, m := range []string{"POST", "PUT", "DELETE"} {
		if r := e.do(m, "/about/", "", []byte("x")); r.status != 405 || r.header.Get("Allow") != "GET, HEAD" {
			t.Errorf("%s: %d %v", m, r.status, r.header)
		}
	}
}

func TestSiteHubRoutesWin(t *testing.T) {
	e, _ := siteEnv(t)
	// API paths keep their JSON answers, never the site's pages
	for _, p := range []string{"/v1", "/v1/", "/v1/nope", "/openai/v1/nope", "/openai", "/health", "/metrics"} {
		r := e.do("GET", p, "", nil)
		if !isJSONErr(r) || strings.Contains(string(r.body), "<h1>") {
			t.Errorf("%s: %d %q", p, r.status, r.body)
		}
	}
	if r := e.do("GET", "/v1/nope", "", nil); r.status != 401 && r.status != 404 {
		t.Errorf("/v1/nope: %d", r.status)
	}
	if r := e.do("GET", "/v1/models", "", nil); r.status != 401 {
		t.Errorf("/v1/models: %d", r.status)
	}
	if r := e.do("GET", "/healthz", "", nil); r.status != 200 || !strings.Contains(string(r.body), `"commit":"abc123"`) {
		t.Errorf("/healthz is the hub's: %d %s", r.status, r.body)
	}
	for _, p := range []string{"/livez", "/readyz"} {
		if r := e.do("GET", p, "", nil); r.status != 200 || strings.Contains(string(r.body), "<h1>") {
			t.Errorf("%s: %d %s", p, r.status, r.body)
		}
	}
	for _, p := range []string{"/downloads/x/y", "/updates/manifest.json", "/install.sh", "/public/v1/nope", "/downloads/latest/app.apk"} {
		r := e.do("GET", p, "", nil)
		if strings.Contains(string(r.body), "<h1>") {
			t.Errorf("%s: served by the site: %d %s", p, r.status, r.body)
		}
	}
	if r := e.do("GET", "/admin", "", nil); strings.Contains(string(r.body), "not here") || strings.Contains(string(r.body), "home a") {
		t.Errorf("/admin: %d", r.status)
	}
	if r := e.do("GET", "/account", "", nil); strings.Contains(string(r.body), "not here") || strings.Contains(string(r.body), "home a") {
		t.Errorf("/account: %d", r.status)
	}
	// the API's own security headers stay on API answers
	if r := e.do("GET", "/v1/models", "", nil); r.header.Get("Referrer-Policy") != "no-referrer" {
		t.Errorf("API Referrer-Policy: %q", r.header.Get("Referrer-Policy"))
	}
}

func TestSiteSwapAndOff(t *testing.T) {
	e, base := siteEnv(t)
	// a deploy: new release dir, symlink swapped atomically
	siteFixture(t, filepath.Join(base, "releases", "b"), "b")
	tmp := filepath.Join(base, "current.new")
	os.Symlink(filepath.Join("releases", "b"), tmp)
	if err := os.Rename(tmp, filepath.Join(base, "current")); err != nil {
		t.Fatal(err)
	}
	r := e.do("GET", "/", "", nil)
	if string(r.body) != "<h1>home b</h1>" || r.header.Get("Content-Security-Policy") != "default-src 'self'; script-src 'self' 'sha256-b'" {
		t.Fatalf("after swap: %q %q", r.body, r.header.Get("Content-Security-Policy"))
	}
	// no CSP file: the strict fallback
	os.Remove(filepath.Join(base, "releases", "b", siteCSPFile))
	if r := e.do("GET", "/", "", nil); r.header.Get("Content-Security-Policy") != siteFallbackCSP {
		t.Fatalf("fallback CSP: %q", r.header.Get("Content-Security-Policy"))
	}
	// the directory gone (or without index.html): the hub answers as without a site
	os.Remove(filepath.Join(base, "releases", "b", "index.html"))
	if r := e.do("GET", "/", "", nil); !isJSONErr(r) || r.status != 404 {
		t.Fatalf("no index.html: %d %s", r.status, r.body)
	}
	os.Remove(filepath.Join(base, "current"))
	if r := e.do("GET", "/about/", "", nil); !isJSONErr(r) || r.status != 404 {
		t.Fatalf("no dir: %d %s", r.status, r.body)
	}
}

func TestSiteOffByDefault(t *testing.T) {
	e := newEnv(t, nil)
	if r := e.do("GET", "/", "", nil); r.status != 404 || !isJSONErr(r) {
		t.Fatalf("/ without a site: %d %s", r.status, r.body)
	}
}

func TestSiteNotAudited(t *testing.T) {
	e, _ := siteEnv(t)
	e.do("GET", "/about/", "", nil)
	e.do("GET", "/nope", "", nil)
	e.do("GET", "/v1/models", "", nil)
	e.st.Flush()
	entries, _, err := e.st.AuditPage(50, 0, "", "")
	if err != nil {
		t.Fatal(err)
	}
	api := false
	for _, en := range entries {
		api = api || en.Endpoint == "/v1/models"
		if en.Endpoint == "/about/" || en.Endpoint == "/nope" {
			t.Fatalf("site request audited: %+v", en)
		}
	}
	if !api {
		t.Fatalf("the API request was not audited: %+v", entries)
	}
}

func TestAcceptsEncoding(t *testing.T) {
	cases := map[string]bool{"gzip": true, "GZIP": true, "deflate, gzip;q=0.8": true, "gzip;q=0": false, "gzip;q=0.000": false,
		"gzip ; q=1": true, "x-gzip": false, "": false, "*": false}
	for h, want := range cases {
		if got := acceptsEncoding(h, "gzip"); got != want {
			t.Errorf("%q: %v", h, got)
		}
	}
}
