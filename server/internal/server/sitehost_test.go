// SPDX-License-Identifier: Apache-2.0

package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/config"
)

func siteOnlyEnv(t *testing.T) *env {
	base := t.TempDir()
	siteFixture(t, base, "a")
	return newEnv(t, func(c *config.Config) {
		c.Web.SiteDir = base
		c.Web.SiteOnlyHosts = []string{"project.example.org"}
	})
}

func TestSiteOnlyHostServesSite(t *testing.T) {
	e := siteOnlyEnv(t)
	for _, h := range []string{"project.example.org", "PROJECT.example.org:443", "project.example.org."} {
		r := e.do("GET", "/", "", nil, "Host", h)
		if r.status != 200 || !strings.Contains(string(r.body), "home a") {
			t.Errorf("%s /: %d %s", h, r.status, r.body)
		}
		if r.header.Get("Content-Security-Policy") == "" {
			t.Errorf("%s: no CSP", h)
		}
	}
	if r := e.do("GET", "/about/", "", nil, "Host", "project.example.org"); r.status != 200 || !strings.Contains(string(r.body), "about") {
		t.Errorf("/about/: %d", r.status)
	}
	// the public endpoints the site calls still reach the hub
	if r := e.do("GET", "/public/v1/registry", "", nil, "Host", "project.example.org"); r.status != 200 {
		t.Errorf("/public/v1/registry: %d %s", r.status, r.body)
	}
}

func TestSiteOnlyHostBlocksHub(t *testing.T) {
	e := siteOnlyEnv(t)
	blocked := []string{
		"/v1", "/v1/models", "/v1/nodes/connect", "/v1/admin/keys", "/openai/v1/models", "/anthropic/v1/messages",
		"/admin", "/admin/", "/account", "/account/login", "/healthz", "/livez", "/readyz", "/metrics", "/health",
		"/install.sh", "/downloads/latest/app.apk", "/updates/manifest.json", "/public/v1/nope",
		"/public/v1/registry/../../../admin", "/public/registry/../../v1/models",
	}
	for _, p := range blocked {
		for _, m := range []string{"GET", "POST"} {
			r := e.do(m, p, adminKey, nil, "Host", "project.example.org")
			if r.status == 200 || isJSONErr(r) {
				t.Errorf("%s %s on the site-only host: %d %s", m, p, r.status, r.body)
			}
		}
	}
	// the same paths still work on other hosts
	if r := e.do("GET", "/v1/admin/keys", adminKey, nil); r.status != 200 {
		t.Errorf("admin API on the hub host: %d", r.status)
	}
	if r := e.do("GET", "/healthz", "", nil); r.status != 200 {
		t.Errorf("/healthz on the hub host: %d", r.status)
	}
	// a site file named like a hub route never shadows it on the site-only host
	if err := os.MkdirAll(filepath.Join(e.srv.cfg.Web.SiteDir, "admin"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(e.srv.cfg.Web.SiteDir, "admin", "index.html"), []byte("<h1>fake admin</h1>"), 0o644)
	if r := e.do("GET", "/admin/", "", nil, "Host", "project.example.org"); r.status != 404 || strings.Contains(string(r.body), "fake admin") {
		t.Errorf("/admin/ shadowed: %d %s", r.status, r.body)
	}
}

func TestSiteOnlyHostWithoutSite(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.Web.SiteOnlyHosts = []string{"project.example.org"} })
	if r := e.do("GET", "/v1/models", "", nil, "Host", "project.example.org"); r.status != 404 || isJSONErr(r) {
		t.Errorf("no site: %d %s", r.status, r.body)
	}
}

func TestSiteOnlyHostsConfig(t *testing.T) {
	for _, tc := range []struct {
		hosts []string
		ok    bool
	}{
		{[]string{"kinherd.dev", "www.kinherd.dev"}, true},
		{[]string{"Example.ORG."}, true},
		{[]string{"https://example.org"}, false},
		{[]string{"example.org:443"}, false},
		{[]string{"example.org/x"}, false},
		{[]string{"localhost"}, false},
		{[]string{"*.example.org"}, false},
	} {
		c := config.Default()
		c.Web.SiteOnlyHosts = tc.hosts
		err := c.Validate(func(string) string { return "" })
		if flagged := err != nil && strings.Contains(err.Error(), "siteOnlyHosts"); flagged == tc.ok {
			t.Errorf("%v: %v", tc.hosts, err)
		}
	}
}
