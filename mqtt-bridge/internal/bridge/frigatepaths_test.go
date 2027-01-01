// SPDX-License-Identifier: Apache-2.0

package bridge

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// On the Frigate host, {"url": …} requests (and the bridge's own snapshot fetches) may only reach the event
// snapshot path: Frigate's internal port serves every camera's media and its config without authentication.
func TestFrigateURLPathsRestricted(t *testing.T) {
	e := newEnv(t, opts{})
	f := e.b.cfg.Frigate.URL
	host := strings.TrimPrefix(f, "http://")
	for i, u := range []string{
		f + "/api/config",
		f + "/api/config/raw",
		f + "/api/events/e1/clip.mp4",
		f + "/api/garden/latest.jpg?crop=1",
		f + "/api/events/../config?crop=1",
		f + "/api/events/./e1/snapshot.jpg?crop=1",
		f + "/api/events/%2e%2e/snapshot.jpg?crop=1",
		f + "/api/events/a%2Fb/snapshot.jpg?crop=1",
		f + "/api/events/%252e%252e/snapshot.jpg?crop=1",
		f + "/api/events/%65%31/snapshot.jpg?crop=1",
		f + "/api/events/e1/snapshot.jpg%3Fcrop=1",
		f + "/api/events/e1/snapshot.jpg/../../config?crop=1",
		f + "//api/events/e1/snapshot.jpg?crop=1",
		f + "/API/events/e1/snapshot.jpg?crop=1",
		f + "/api/events/e1/snapshot.jpg;x?crop=1",
		f + "/api/events/e1/snapshot.jpg?crop=1&path=/api/config",
		f + "/api/events/e1/snapshot.jpg?crop=1&crop=1",
		f + "/api/events/e1/snapshot.jpg?crop=%31",
		f + "/api/events/e1/snapshot.jpg?crop=1;h=1",
		"http://user@" + host + "/api/events/e1/snapshot.jpg?crop=1",
		"ftp://" + host + "/api/events/e1/snapshot.jpg",
	} {
		id := fmt.Sprintf("p%d", i)
		body := fmt.Sprintf(`{"id":%q,"url":%q}`, id, u)
		e.publish("aigw/request/bird", []byte(body))
		if r := decode(t, e.next("aigw/result/bird/"+id).payload); r.OK || r.Error.Code != "url_not_allowed" {
			t.Errorf("%s: result %+v, want url_not_allowed", u, r.Error)
		}
	}
	// A forged Frigate event id ".." must not walk out of /api/events/ either.
	e.publish("frigate/events", frigateMsg("new", "..", "garden", "bird", 0.9))
	if r := decode(t, e.next("aigw/result/bird/..").payload); r.OK || r.Error.Code != "url_not_allowed" {
		t.Errorf("event id ..: result %+v, want url_not_allowed", r.Error)
	}
	if n := e.hubHits.Load(); n != 0 {
		t.Fatalf("hub called %d times with a refused Frigate path", n)
	}
}

// A redirect from another allowed host to a refused Frigate path is refused too.
func TestFrigateRedirectToRefusedPath(t *testing.T) {
	var target atomic.Value
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.Load().(string), http.StatusFound)
	}))
	defer redir.Close()
	// Both test servers listen on 127.0.0.1, the Frigate host name: reach the redirector as localhost.
	other := strings.Replace(redir.URL, "127.0.0.1", "localhost", 1)
	e := newEnv(t, opts{yaml: "fetch: {allowHosts: ['" + strings.TrimPrefix(other, "http://") + "']}"})
	target.Store(e.b.cfg.Frigate.URL + "/api/config")
	e.publish("aigw/request/bird", []byte(`{"id":"rd","url":"`+other+`/x.jpg"}`))
	if r := decode(t, e.next("aigw/result/bird/rd").payload); r.OK || r.Error.Code != "fetch_failed" {
		t.Fatalf("result %+v, want the redirect refused", r.Error)
	}
	if e.hubHits.Load() != 0 {
		t.Fatal("a redirected Frigate config reached the hub")
	}
}

func TestFrigateAllowedPathsWiden(t *testing.T) {
	f := newFetcher([]string{"frigate"}, 1<<20, time.Second, "http://frigate:5000", []string{"/api/*/latest.jpg", "/api/events/*/thumbnail.jpg"})
	for raw, ok := range map[string]bool{
		"http://frigate:5000/api/events/e1/snapshot.jpg?crop=1&h=300": true,
		"http://frigate:5000/api/garden/latest.jpg?h=480":             true,
		"http://frigate:5000/api/events/e1/thumbnail.jpg":             true,
		"http://other:80/api/garden/latest.jpg":                       false, // host not allowed
		"http://frigate:5000/api/config":                              false,
		"http://frigate:8971/api/config":                              false, // any port of the Frigate host
		"http://FRIGATE:5000/api/config":                              false,
		"http://frigate:5000/api/garden/sub/latest.jpg":               false,
		"http://frigate:5000/api/events/e1/clip.mp4":                  false,
		"http://frigate:5000/api/../latest.jpg":                       false,
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := f.check(u) == nil; got != ok {
			t.Errorf("%s: allowed %v, want %v", raw, got, ok)
		}
	}
}

func TestFrigateAllowedPathsValidated(t *testing.T) {
	kf := keyFile(t)
	base := "hub: {url: https://h, keyFile: " + kf + "}\nmqtt: {url: mqtt://b}\n"
	for _, p := range []string{"api/x", "/api/../x", "/api//x", "/api/x?h=1", "/api/%2e/x", "/api/**/x",
		// these would reopen /api/config and other JSON: the last segment must be an image file name
		"/*", "/api/*", "/api/*/*", "/*/*/*", "/api/config", "/api/events/*/clip.mp4", "/api/*/latest.jpg/*", "/api/.jpg"} {
		y := base + "frigate: {url: 'http://f:5000', rules: [{name: x, model: m}], allowedPaths: ['" + p + "']}"
		if _, err := ParseConfig([]byte(y)); err == nil || !strings.Contains(err.Error(), "frigate.allowedPaths") {
			t.Errorf("%q: err %v", p, err)
		}
	}
	if _, err := ParseConfig([]byte(base + "frigate: {allowedPaths: ['/api/*/latest.jpg']}")); err == nil || !strings.Contains(err.Error(), "need frigate.url") {
		t.Errorf("without frigate.url: %v", err)
	}
	if _, err := ParseConfig([]byte(base + "frigate: {url: 'http://f:5000', rules: [{name: x, model: m}], allowedPaths: ['/api/*/latest.jpg', '/api/*/latest.webp', '/api/events/*/thumbnail.png', '/clips/*/a.jpeg']}")); err != nil {
		t.Errorf("valid pattern: %v", err)
	}
}

// frigate.url behind a reverse proxy carries a path prefix: the patterns apply below it, and nothing outside
// it may be fetched from that host.
func TestFrigatePathsBelowURLPrefix(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ha/api/frigate/api/events/e1/snapshot.jpg" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("jpeg"))
	}))
	defer srv.Close()
	base := srv.URL + "/ha/api/frigate"
	f := newFetcher(nil, 1<<20, time.Second, base, []string{"/api/*/latest.jpg"})
	rule := FrigateRule{Crop: new(bool)}
	*rule.Crop = true
	b, err := f.Get(t.Context(), rule.snapshotURL(base, "e1"))
	if err != nil || string(b) != "jpeg" {
		t.Fatalf("the bridge's own snapshot fetch: %q, %v", b, err)
	}
	for raw, ok := range map[string]bool{
		base + "/api/events/e1/snapshot.jpg?crop=1":             true, // a {"url": …} request
		base + "/api/garden/latest.jpg?h=480":                   true,
		srv.URL + "/api/events/e1/snapshot.jpg?crop=1":          false, // outside the prefix
		srv.URL + "/ha/api/events/e1/snapshot.jpg":              false,
		srv.URL + "/ha/api/frigatex/api/events/e1/snapshot.jpg": false,
		base + "/api/config":                                    false,
		base + "/../frigate/api/events/e1/snapshot.jpg":         false,
		srv.URL + "/ha/api/states":                              false,
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := f.check(u) == nil; got != ok {
			t.Errorf("%s: allowed %v, want %v", raw, got, ok)
		}
	}
}

func TestFrigateURLPrefixValidated(t *testing.T) {
	kf := keyFile(t)
	base := "hub: {url: https://h, keyFile: " + kf + "}\nmqtt: {url: mqtt://b}\n"
	for u, ok := range map[string]bool{
		"http://f:5000":               true,
		"http://f:5000/":              true,
		"https://nvr.lan/frigate":     true,
		"http://ha:8123/api/frigate/": true,
		"http://ha:8123/api/../x":     false,
		"http://ha:8123/api/%2e%2e":   false,
		"http://ha:8123/api/*":        false,
		"http://ha:8123/frigate?x=1":  false,
		"http://ha:8123//frigate":     false,
	} {
		_, err := ParseConfig([]byte(base + "frigate: {url: '" + u + "', rules: [{name: x, model: m}]}"))
		if (err == nil) != ok {
			t.Errorf("%s: err %v, want ok=%v", u, err, ok)
		}
	}
}

// The snapshot query takes at most 5 digits per value: a larger height would make the bridge refuse its own fetch.
func TestFrigateRuleHeightBounded(t *testing.T) {
	kf := keyFile(t)
	base := "hub: {url: https://h, keyFile: " + kf + "}\nmqtt: {url: mqtt://b}\n"
	for h, ok := range map[string]bool{"0": true, "1": true, "99999": true, "100000": false, "-1": false} {
		_, err := ParseConfig([]byte(base + "frigate: {url: 'http://f:5000', rules: [{name: x, model: m, height: " + h + "}]}"))
		if (err == nil) != ok || err != nil && !strings.Contains(err.Error(), "height") {
			t.Errorf("height %s: err %v, want ok=%v", h, err, ok)
		}
	}
}
