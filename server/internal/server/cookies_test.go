// SPDX-License-Identifier: Apache-2.0

package server

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/config"
)

// Which requests get a cookie without Secure: plain http to a loopback name or address, and no sign of a proxy. The
// sender's address does not count: with Docker on a Mac the browser next to the hub arrives from another one.
func TestCookiesSecure(t *testing.T) {
	const plain, secure = false, true
	e := accountEnv(t, nil)
	off := accountEnv(t, func(c *config.Config) { c.Admin.CookieSecure = false })
	for _, c := range []struct {
		scheme, host, from string
		want               bool
		headers            []string
	}{
		{"http", "localhost:8080", "127.0.0.1:5000", plain, nil},
		{"http", "localhost", "[::1]:5000", plain, nil},
		{"http", "LocalHost:8080", "127.0.0.1:5000", plain, nil},
		{"http", "127.0.0.1:8080", "127.0.0.1:5000", plain, nil},
		{"http", "127.8.9.1:8080", "127.0.0.1:5000", plain, nil},
		{"http", "[::1]:8080", "[::1]:5000", plain, nil},
		{"http", "[::1]", "[::1]:5000", plain, nil},
		{"http", "localhost:8080", "172.17.0.1:5000", plain, nil},
		{"http", "localhost:8080", "127.0.0.1:5000", plain, []string{"Referer", "http://localhost:8080/admin/login"}},
		{"http", "localhost:8080", "127.0.0.1:5000", plain, []string{"User-Agent", "Safari", "Accept-Language", "pt"}},

		{"https", "localhost:8443", "127.0.0.1:5000", secure, nil},
		{"https", "127.0.0.1:8443", "127.0.0.1:5000", secure, nil},
		{"https", "hub.example", "192.0.2.7:5000", secure, nil},
		{"http", "hub.example", "127.0.0.1:5000", secure, nil},
		{"http", "hub.local:8080", "192.168.1.9:5000", secure, nil},
		{"http", "192.168.1.5:8080", "192.168.1.9:5000", secure, nil},
		{"http", "0.0.0.0:8080", "127.0.0.1:5000", secure, nil},
		{"http", "localhost.example:8080", "127.0.0.1:5000", secure, nil},
		{"http", "127.0.0.1.example", "127.0.0.1:5000", secure, nil},
		{"http", "app.localhost:8080", "127.0.0.1:5000", secure, nil},
		{"http", "", "127.0.0.1:5000", secure, nil},

		// a proxy on this machine that asks for localhost
		{"http", "localhost:8080", "127.0.0.1:5000", secure, []string{"X-Forwarded-For", "192.0.2.7"}},
		{"http", "localhost:8080", "127.0.0.1:5000", secure, []string{"X-Forwarded-For", ""}},
		{"http", "localhost:8080", "127.0.0.1:5000", secure, []string{"X-Forwarded-Proto", "http"}},
		{"http", "localhost:8080", "127.0.0.1:5000", secure, []string{"X-Forwarded-Host", "hub.example"}},
		{"http", "localhost:8080", "127.0.0.1:5000", secure, []string{"X-Forwarded-Ssl", "on"}},
		{"http", "localhost:8080", "127.0.0.1:5000", secure, []string{"Forwarded", "for=192.0.2.7"}},
		{"http", "localhost:8080", "127.0.0.1:5000", secure, []string{"Via", "1.1 proxy"}},
		{"http", "localhost:8080", "127.0.0.1:5000", secure, []string{"X-Real-IP", "192.0.2.7"}},
		{"http", "localhost:8080", "127.0.0.1:5000", secure, []string{"X-Client-IP", "192.0.2.7"}},
		{"http", "localhost:8080", "127.0.0.1:5000", secure, []string{"X-Original-Host", "hub.example"}},
		{"http", "localhost:8080", "127.0.0.1:5000", secure, []string{"True-Client-IP", "192.0.2.7"}},
		{"http", "localhost:8080", "127.0.0.1:5000", secure, []string{"CF-Connecting-IP", "192.0.2.7"}},
		{"http", "localhost:8080", "127.0.0.1:5000", secure, []string{"CF-Ray", "1"}},
		{"http", "localhost:8080", "127.0.0.1:5000", secure, []string{"CDN-Loop", "cloudflare"}},
		{"http", "localhost:8080", "127.0.0.1:5000", secure, []string{"Front-End-Https", "on"}},
		// one that adds no header: the page's own address tells
		{"http", "localhost:8080", "127.0.0.1:5000", secure, []string{"Referer", "https://hub.example/admin/login"}},
		{"http", "localhost:8080", "127.0.0.1:5000", secure, []string{"Referer", "https://localhost/admin/login"}},
		{"http", "localhost:8080", "127.0.0.1:5000", secure, []string{"Origin", "https://localhost:8080"}},
	} {
		name := strings.Join(append([]string{c.scheme, c.host, c.from}, c.headers...), " ")
		ask := func(h http.Handler, method, path string, form url.Values, cookies ...*http.Cookie) *http.Response {
			r := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
			r.Host, r.RemoteAddr = c.host, c.from
			if c.scheme == "https" {
				r.TLS = &tls.ConnectionState{}
			}
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			for i := 0; i < len(c.headers); i += 2 {
				r.Header.Set(c.headers[i], c.headers[i+1])
			}
			for _, k := range cookies {
				r.AddCookie(k)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			return w.Result()
		}
		for _, hub := range []struct {
			s    *Server
			want bool
		}{{e.srv, c.want}, {off.srv, plain}} {
			hub.s.cfg.PublicBase = c.scheme + "://" + c.host // /account answers only there
			h := hub.s.Handler()
			got := map[string]*http.Cookie{}
			keep := func(res *http.Response) {
				for _, k := range res.Cookies() {
					got[k.Name] = k
				}
			}
			keep(ask(h, "GET", "/account/signin", nil))
			keep(ask(h, "GET", "/admin/login", nil))
			if got[loginCookie] == nil || len(got) != 2 {
				t.Fatalf("%s: cookies of the sign-in pages %v", name, got)
			}
			keep(ask(h, "POST", "/admin/login", url.Values{"csrf": {got[loginCookie].Value}, "key": {adminKey}}, got[loginCookie]))
			// a page that is not the hub's gets no session at all
			if got[sessionCookie] == nil && !strings.Contains(name, "https://") {
				t.Errorf("%s: no session", name)
			}
			for _, k := range got {
				if k.Secure != hub.want || !k.HttpOnly || k.SameSite != http.SameSiteStrictMode {
					t.Errorf("%s: %s, want Secure %v", name, k, hub.want)
				}
			}
		}
	}
}

// A hub with an https address keeps its cookies Secure for requests to localhost too: with the default settings of some
// proxies nothing in the request tells that it came through one.
func TestCookiesSecureBehindAQuietProxy(t *testing.T) {
	e := newEnv(t, nil)
	for base, secure := range map[string]bool{"https://hub.example": true, "": false, "http://localhost:8080": false} {
		e.srv.cfg.PublicBase = base
		for _, host := range []string{"127.0.0.1:8080", "localhost:8080"} {
			ask := func(method string, form url.Values, cookies ...*http.Cookie) *http.Cookie {
				t.Helper()
				r := httptest.NewRequest(method, "/admin/login", strings.NewReader(form.Encode()))
				r.Host = host
				r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				if method == "POST" {
					r.Header.Set("Origin", "null") // what the hub's own referrer policy makes of it
				}
				for _, c := range cookies {
					r.AddCookie(c)
				}
				w := httptest.NewRecorder()
				e.srv.Handler().ServeHTTP(w, r)
				got := w.Result().Cookies()
				if len(got) == 0 {
					t.Fatalf("%q, %s %s: no cookie, %d", base, method, host, w.Code)
				}
				return got[0]
			}
			login := ask("GET", nil)
			session := ask("POST", url.Values{"csrf": {login.Value}, "key": {adminKey}}, login)
			if session.Name != sessionCookie || login.Secure != secure || session.Secure != secure {
				t.Errorf("publicBase %q, asked for %s: want Secure %v, got %s and %s", base, host, secure, login, session)
			}
		}
	}
}
