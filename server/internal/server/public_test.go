// SPDX-License-Identifier: Apache-2.0

package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
)

func TestPublicRegistry(t *testing.T) {
	e := newEnv(t, func(c *config.Config) {
		c.Public.Origins = []string{"https://hub.example.com"}
		c.Public.RegistryPerMinute = 5
	})
	p50 := 3.0
	e.node("secret-node-name", fakenode.Options{Device: protocol.Device{Manufacturer: "Acme", Model: "Box"},
		Benchmark: []protocol.BenchResult{{Model: "stub-embed", Version: "1", Backend: "cpu", Status: "works", P50MS: &p50}}})
	for i := 0; i < 100; i++ { // wait for the node's benchmark to be ingested
		if res, _ := e.st.Results(storeFilterModel("stub-embed")); len(res) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	r := e.do("GET", "/public/v1/registry", "", nil, "Origin", "https://hub.example.com")
	if r.status != 200 || r.header.Get("Access-Control-Allow-Origin") != "https://hub.example.com" || r.header.Get("Cache-Control") != "public, max-age=300" {
		t.Fatalf("public registry: %d %v", r.status, r.header)
	}
	body := string(r.body)
	if strings.Contains(body, "submittedBy") || strings.Contains(body, "secret-node-name") || strings.Contains(body, "127.0.0.1") || !strings.Contains(body, "TCL Smart TV Pro") {
		t.Fatalf("public registry leaks private data or misses seed: %s", body)
	}
	etag := r.header.Get("ETag")
	if r := e.do("GET", "/public/v1/registry", "", nil, "If-None-Match", etag); r.status != 304 {
		t.Fatalf("etag: %d", r.status)
	}
	if r := e.do("GET", "/public/v1/registry", "", nil, "Origin", "https://evil.example"); r.header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("CORS allowed for a foreign origin")
	}
	if r := e.do("OPTIONS", "/public/v1/waitlist", "", nil, "Origin", "https://evil.example"); r.status != 403 {
		t.Fatalf("foreign preflight: %d", r.status)
	}
	if r := e.do("OPTIONS", "/public/v1/waitlist", "", nil, "Origin", "https://hub.example.com"); r.status != 204 || !strings.Contains(r.header.Get("Access-Control-Allow-Methods"), "POST") {
		t.Fatalf("preflight: %d %v", r.status, r.header)
	}
	if r := e.do("GET", "/public/v1/registry/devices", "", nil); r.status != 200 || strings.Contains(string(r.body), `"id"`) {
		t.Fatalf("devices: %d %s", r.status, r.body)
	}
	// 5/min per IP: 2 registry + 1 devices so far (304 counts too)
	e.do("GET", "/public/v1/registry/models", "", nil)
	if r := e.do("GET", "/public/v1/registry/models", "", nil); r.status != 429 || r.header.Get("Retry-After") == "" {
		t.Fatalf("rate limit: %d", r.status)
	}
}

func TestPublicWaitlist(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.Public.WaitlistPerHour = 5 })
	post := func(body string, hdr ...string) resp {
		return e.do("POST", "/public/v1/waitlist", "", []byte(body), hdr...)
	}
	r := post(`{"email":"Ada@Example.com","name":"Ada","useCase":"cameras","consent":true}`)
	if r.status != 202 || strings.Contains(strings.ToLower(string(r.body)), "ada@example.com") {
		t.Fatalf("sign-up: %d %s", r.status, r.body)
	}
	if r := post(`{"email":"ada@example.com","consent":true}`); r.status != 202 { // duplicate: same answer
		t.Fatalf("duplicate: %d", r.status)
	}
	if r := post(`{"email":"bot@example.com","consent":true,"website":"http://spam"}`); r.status != 202 { // honeypot
		t.Fatalf("honeypot: %d", r.status)
	}
	if r := post(`{"email":"not-an-email","consent":true}`); r.status != 400 {
		t.Fatalf("bad email: %d", r.status)
	}
	if r := post("email=bob%40example.org&consent=on", "Content-Type", "application/x-www-form-urlencoded"); r.status != 202 {
		t.Fatalf("form post: %d %s", r.status, r.body)
	}
	if r := post(`{"email":"x@example.com","consent":true}`); r.status != 429 { // 6th from this IP within the hour
		t.Fatalf("rate limit: %d", r.status)
	}
	list, _ := e.st.Waitlist(0)
	if len(list) != 2 || list[1].Email != "ada@example.com" || list[1].UseCase != "cameras" {
		t.Fatalf("stored %+v", list)
	}
	if e := (newEnv(t, nil)); e.do("POST", "/public/v1/waitlist", "", []byte(`{"email":"a@b.co"}`)).status != 400 {
		t.Fatal("missing consent accepted")
	}
	// dashboard page + CSV with formula neutralised
	_, _ = e.st.AddWaitlist(storeEntry("=cmd@example.com", "=HYPERLINK(\"x\")"))
	b := newBrowser(e)
	_, page, h := b.get("/admin/login")
	b.keepCookies(h)
	_, _, h = b.post("/admin/login", url.Values{"csrf": {csrfOf(t, page)}, "key": {adminKey}})
	b.keepCookies(h)
	if st, body, _ := b.get("/admin/waitlist"); st != 200 || !strings.Contains(body, "ada@example.com") {
		t.Fatalf("waitlist page %d", st)
	}
	st, csvBody, hd := b.get("/admin/waitlist.csv")
	if st != 200 || !strings.HasPrefix(hd.Get("Content-Type"), "text/csv") || !strings.Contains(csvBody, `'=HYPERLINK`) || !strings.Contains(csvBody, "bob@example.org") {
		t.Fatalf("csv %d %s", st, csvBody)
	}
	if st, _, _ := newBrowser(e).get("/admin/waitlist.csv"); st != 303 {
		t.Fatalf("csv without session: %d", st)
	}
}

// A closed waitlist (public.waitlistEnabled false) answers 410 Gone in the API's error shape, stores nothing, and
// leaves the stored entries and the dashboard's views of them alone.
func TestPublicWaitlistClosed(t *testing.T) {
	e := newEnv(t, func(c *config.Config) {
		c.Public.WaitlistEnabled = false
		c.Public.WaitlistPerHour = 1
		c.Public.Origins = []string{"https://hub.example.com"}
	})
	_, _ = e.st.AddWaitlist(storeEntry("early@example.com", "Early"))
	for i := 0; i < 3; i++ { // above waitlistPerHour: a closed list never answers 429
		r := e.do("POST", "/public/v1/waitlist", "", []byte(`{"email":"late@example.com","consent":true}`), "Origin", "https://hub.example.com")
		if r.status != 410 || r.json(t)["error"].(map[string]any)["code"] != "gone" || r.json(t)["error"].(map[string]any)["message"] != "the waitlist is closed" {
			t.Fatalf("closed: %d %s", r.status, r.body)
		}
		if r.header.Get("Access-Control-Allow-Origin") != "https://hub.example.com" {
			t.Fatalf("closed answer without CORS: %v", r.header)
		}
	}
	if r := e.do("POST", "/public/v1/waitlist", "", []byte("email=bob%40example.org&consent=on"), "Content-Type", "application/x-www-form-urlencoded"); r.status != 410 {
		t.Fatalf("closed form post: %d %s", r.status, r.body)
	}
	if r := e.do("GET", "/public/v1/waitlist", "", nil); r.status != 405 {
		t.Fatalf("GET: %d", r.status)
	}
	list, _ := e.st.Waitlist(0)
	if len(list) != 1 || list[0].Email != "early@example.com" {
		t.Fatalf("stored %+v", list)
	}
	b := newBrowser(e)
	_, page, h := b.get("/admin/login")
	b.keepCookies(h)
	_, _, h = b.post("/admin/login", url.Values{"csrf": {csrfOf(t, page)}, "key": {adminKey}})
	b.keepCookies(h)
	if st, body, _ := b.get("/admin/waitlist"); st != 200 || !strings.Contains(body, "early@example.com") {
		t.Fatalf("waitlist page %d", st)
	}
	if st, csvBody, _ := b.get("/admin/waitlist.csv"); st != 200 || !strings.Contains(csvBody, "early@example.com") {
		t.Fatalf("csv %d", st)
	}
}

func TestWaitlistFormWithoutJavaScript(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.Public.Origins = []string{"https://site.example"} })
	form := "email=nojs%40example.com&consent=on&website="
	r := e.do("POST", "/public/v1/waitlist", "", []byte(form), "Content-Type", "application/x-www-form-urlencoded", "Origin", "https://site.example")
	if r.status != 303 || r.header.Get("Location") != "https://site.example/waitlist/thanks/" {
		t.Fatalf("form from the website: %d %v %s", r.status, r.header, r.body)
	}
	// another origin: no redirect to it, a small HTML page instead
	r = e.do("POST", "/public/v1/waitlist", "", []byte("email=other%40example.com&consent=on"), "Content-Type", "application/x-www-form-urlencoded", "Origin", "https://evil.example")
	if r.status != 202 || r.header.Get("Location") != "" || !strings.Contains(string(r.body), "on the list") || !strings.HasPrefix(r.header.Get("Content-Type"), "text/html") {
		t.Fatalf("form from elsewhere: %d %v %s", r.status, r.header, r.body)
	}
	// a validation error is an HTML page too, and the JSON API is unchanged
	r = e.do("POST", "/public/v1/waitlist", "", []byte("email=bad&consent=on"), "Content-Type", "application/x-www-form-urlencoded", "Origin", "https://site.example")
	if r.status != 400 || !strings.Contains(string(r.body), "Go back") || strings.Contains(string(r.body), "<script") {
		t.Fatalf("form error: %d %s", r.status, r.body)
	}
	r = e.do("POST", "/public/v1/waitlist", "", []byte(`{"email":"json@example.com","consent":true}`), "Content-Type", "application/json")
	if r.status != 202 || !strings.HasPrefix(r.header.Get("Content-Type"), "application/json") {
		t.Fatalf("json: %d %v", r.status, r.header)
	}
}

// One host usually holds a whole IPv6 /64: its addresses share one limit; the next /64 has its own.
func TestPublicLimitsCountAnIPv6NetworkOnce(t *testing.T) {
	for path, method := range map[string]string{"/public/v1/estimate": "POST", "/public/v1/registry": "GET", "/public/registry": "GET"} {
		h := newEnv(t, func(c *config.Config) { c.Public.EstimatePerMinute, c.Public.RegistryPerMinute = 3, 3 }).srv.Handler()
		ask := func(addr string) int {
			r := httptest.NewRequest(method, path, strings.NewReader("{}"))
			r.RemoteAddr = "[" + addr + "]:40000"
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			return w.Code
		}
		limited := 0
		for i := range 20 {
			if ask(fmt.Sprintf("2001:4860:1:2::%x", i+1)) == http.StatusTooManyRequests {
				limited++
			}
		}
		if limited != 17 || ask("2001:4860:1:3::1") == http.StatusTooManyRequests {
			t.Errorf("%s: %d of 20 addresses of one /64 refused, want 17; or the next /64 is refused too", path, limited)
		}
	}
}
