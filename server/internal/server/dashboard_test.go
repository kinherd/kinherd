// SPDX-License-Identifier: Apache-2.0

package server

import (
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/fakenode"
)

var csrfRe = regexp.MustCompile(`name="csrf" value="([0-9a-f]{64})"`)

type browser struct {
	t *testing.T
	e *env
	c *http.Client
}

func newBrowser(e *env) *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{t: e.t, e: e, c: &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func (b *browser) get(path string) (int, string, http.Header) {
	b.t.Helper()
	res, err := b.c.Get(b.e.ts.URL + path)
	if err != nil {
		b.t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(body), res.Header
}

func (b *browser) post(path string, form url.Values, hdr ...string) (int, string, http.Header) {
	b.t.Helper()
	req, _ := http.NewRequest("POST", b.e.ts.URL+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	res, err := b.c.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(body), res.Header
}

func csrfOf(t *testing.T, html string) string {
	t.Helper()
	m := csrfRe.FindStringSubmatch(html)
	if m == nil {
		t.Fatalf("no csrf token in page")
	}
	return m[1]
}

// The test server is plain http, so the jar would drop Secure cookies; copy them by hand.
func (b *browser) keepCookies(h http.Header) {
	u, _ := url.Parse(b.e.ts.URL)
	var cs []*http.Cookie
	for _, line := range h.Values("Set-Cookie") {
		c, err := http.ParseSetCookie(line)
		if err == nil {
			c.Secure = false
			cs = append(cs, c)
		}
	}
	b.c.Jar.SetCookies(u, cs)
}

func TestDashboardLoginAndCSRF(t *testing.T) {
	e := newEnv(t, nil)
	e.node("tv", fakenode.Options{Name: "Living Room TV"})
	b := newBrowser(e)
	if st, _, h := b.get("/admin"); st != 303 || h.Get("Location") != "/admin/login" {
		t.Fatalf("unauthenticated: %d %v", st, h)
	}
	st, page, h := b.get("/admin/login")
	if st != 200 || !strings.Contains(h.Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Fatalf("login page %d", st)
	}
	b.keepCookies(h)
	tok := csrfOf(t, page)
	if st, body, _ := b.post("/admin/login", url.Values{"csrf": {tok}, "key": {"wrong-key"}}); st != 401 || !strings.Contains(body, "Wrong admin key") {
		t.Fatalf("wrong key: %d", st)
	}
	if st, body, _ := b.post("/admin/login", url.Values{"csrf": {strings.Repeat("0", 64)}, "key": {adminKey}}); st == 303 || !strings.Contains(body, "expired") {
		t.Fatalf("login without matching csrf accepted: %d", st)
	}
	_, page, h = b.get("/admin/login")
	b.keepCookies(h)
	st, _, h = b.post("/admin/login", url.Values{"csrf": {csrfOf(t, page)}, "key": {adminKey}}, "X-Forwarded-Proto", "https")
	if st != 303 {
		t.Fatalf("login: %d", st)
	}
	var sess *http.Cookie
	for _, line := range h.Values("Set-Cookie") {
		if c, _ := http.ParseSetCookie(line); c != nil && c.Name == sessionCookie && c.Value != "" {
			sess = c
		}
	}
	if sess == nil || !sess.Secure || !sess.HttpOnly || sess.SameSite != http.SameSiteStrictMode || sess.Path != "/admin" {
		t.Fatalf("session cookie %+v", sess)
	}
	b.keepCookies(h)

	for path, want := range map[string]string{
		"/admin": "nodes online", "/admin/nodes": "Living Room TV", "/admin/models": "stub-embed", "/admin/usage": "Per key",
		"/admin/audit": "Audit log", "/admin/registry?device=tcl": "SELinux", "/admin/registry": "Model × device", "/admin/keys": "Create a key",
	} {
		st, body, h := b.get(path)
		if st != 200 || !strings.Contains(body, want) || h.Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %d, want %q", path, st, want)
		}
	}
	_, page, _ = b.get("/admin/keys")
	tok = csrfOf(t, page)
	if st, _, _ := b.post("/admin/keys", url.Values{"name": {"ha"}}); st != 403 {
		t.Fatalf("form without csrf: %d", st)
	}
	if st, _, _ := b.post("/admin/keys", url.Values{"csrf": {tok}, "name": {"ha"}}, "Origin", "https://evil.example"); st != 403 {
		t.Fatalf("cross-origin post: %d", st)
	}
	st, body, _ := b.post("/admin/keys", url.Values{"csrf": {tok}, "name": {"ha"}, "kind": {"client"}, "scopes": {"clip-*, stub-embed"}, "rate": {"30"}})
	m := regexp.MustCompile(`<pre class="copy">(sk-aigw-[A-Za-z0-9]+)</pre>`).FindStringSubmatch(body)
	if st != 200 || m == nil {
		t.Fatalf("create key: %d", st)
	}
	if r := e.do("GET", "/v1/models", m[1], nil); r.status != 200 || len(r.json(t)["models"].([]any)) != 1 {
		t.Fatalf("dashboard-created key: %d %s", r.status, r.body)
	}
	if _, body, _ := b.get("/admin/keys"); strings.Contains(body, m[1]) {
		t.Fatal("secret shown again")
	}
	keys, _ := e.st.ListKeys(false)
	var id string
	for _, k := range keys {
		if k.Name == "ha" {
			id = itoa(int(k.ID))
		}
	}
	if st, _, _ := b.post("/admin/keys/"+id+"/revoke", url.Values{"csrf": {tok}}); st != 303 {
		t.Fatalf("revoke: %d", st)
	}
	if r := e.do("GET", "/v1/models", m[1], nil); r.status != 401 {
		t.Fatalf("revoked via dashboard still works: %d", r.status)
	}
	if st, _, _ := b.post("/admin/logout", url.Values{"csrf": {tok}}); st != 303 {
		t.Fatalf("logout %d", st)
	}
	if st, _, _ := b.get("/admin/keys"); st != 303 {
		t.Fatalf("still signed in after logout: %d", st)
	}
}

func TestDashboardLoginLockout(t *testing.T) {
	e := newEnv(t, nil)
	b := newBrowser(e)
	var st int
	for i := 0; i < 11; i++ {
		_, page, h := b.get("/admin/login")
		b.keepCookies(h)
		st, _, _ = b.post("/admin/login", url.Values{"csrf": {csrfOf(t, page)}, "key": {"nope"}})
	}
	if st != 429 {
		t.Fatalf("want lockout after 10 failures, got %d", st)
	}
}
