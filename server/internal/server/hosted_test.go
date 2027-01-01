// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ed25519"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/sealing"
)

func hostedEnv(t *testing.T) *env {
	return newEnv(t, func(c *config.Config) {
		h := config.HostedDefaults()
		c.Hosted, c.LAN, c.Market.Enabled, c.Audit = true, h.LAN, false, h.Audit
		c.Nodes.AllowHTTPSNodes = true
	})
}

func TestHostedRefusesPlaintext(t *testing.T) {
	e := hostedEnv(t)
	job, _ := ecdh.X25519().GenerateKey(nil)
	_, dev, _ := ed25519.GenerateKey(nil)
	var seen []protocol.Run
	e.node("tv", fakenode.Options{JobKey: job, DeviceKey: dev, Seen: func(r protocol.Run) { seen = append(seen, r) },
		Models: append(fakenode.DefaultModels(), textModel()...)})
	waitJobKey(t, e, "tv")
	key := e.key("mac", "client", nil, 0)
	img := jpegBytes(t)

	for _, tc := range []struct{ method, path, ctype string }{
		{"POST", "/v1/models/stub-embed/run", "image/jpeg"},
		{"POST", "/v1/models/stub-text/run", "text/plain"},
		{"POST", "/v1/embed", "text/plain"},
		{"POST", "/openai/v1/embeddings", "application/json"},
		{"POST", "/openai/v1/chat/completions", "application/json"},
		{"POST", "/openai/v1/responses", "application/json"},
		{"GET", "/openai/v1/models", ""},
		{"POST", "/anthropic/v1/messages", "application/json"},
		{"POST", "/anthropic/v1/messages/count_tokens", "application/json"},
	} {
		r := e.do(tc.method, tc.path, key, []byte(`{"model":"stub-embed","input":"x","messages":[]}`), "Content-Type", tc.ctype)
		if r.status != http.StatusPreconditionFailed || !strings.Contains(string(r.body), "sealing_required") || !strings.Contains(string(r.body), "/v1/sealing/keys") {
			t.Errorf("%s %s: %d %s", tc.method, tc.path, r.status, r.body)
		}
	}
	// the Messages API error shape for its clients
	if r := e.do("POST", "/anthropic/v1/messages", key, []byte(`{}`)); !strings.Contains(string(r.body), `"type":"error"`) {
		t.Errorf("Messages API error shape: %s", r.body)
	}
	if len(seen) != 0 {
		t.Fatalf("a plaintext body reached the node: %d runs", len(seen))
	}
	// sealed runs work
	env, pending, err := sealing.SealRequest(job.PublicKey().Bytes(), sealing.Binding{Node: "tv", Model: "stub-embed"}, "image/jpeg", img, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	r := e.do("POST", "/v1/models/stub-embed/run", key, env, "Content-Type", sealing.ContentType)
	if r.status != 200 {
		t.Fatalf("sealed run: %d %s", r.status, r.body)
	}
	if _, _, err := pending.OpenResponse(mustSealed(t, r)); err != nil {
		t.Fatal(err)
	}
	// /v1/route still issues direct tickets; its relay candidate says it takes sealed bodies only
	if r := e.do("POST", "/v1/route", key, []byte(`{"model":"stub-embed"}`)); r.status == 200 && !strings.Contains(string(r.body), `"sealedOnly":true`) {
		t.Fatalf("route: %s", r.body)
	}
	// the dashboard says so
	if _, body := adminDashboard(t, e, "/admin"); !strings.Contains(body, "Hosted mode") || !strings.Contains(body, "412 sealing_required") ||
		!strings.Contains(body, "365 days account events, 30 days ended sign-ins and used or expired codes") {
		t.Fatal("the dashboard does not show hosted mode")
	}
}

func mustSealed(t *testing.T, r resp) []byte {
	t.Helper()
	s, _ := r.json(t)["sealed"].(string)
	b, err := decodeB64(s)
	if err != nil {
		t.Fatalf("sealed answer: %s", r.body)
	}
	return b
}

// No LAN listener in hosted mode: config turns it off, and the LAN handler serves nothing should one be wired.
func TestHostedHasNoLANListener(t *testing.T) {
	cfg, err := config.Load("", func(k string) string { return map[string]string{"AIGW_HOSTED": "1"}[k] })
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.LAN.ListenerOff() || cfg.LAN.MDNS || len(lanEndpoints(cfg)) != 0 {
		t.Fatalf("hosted LAN config %+v", cfg.LAN)
	}
	e := hostedEnv(t)
	lan := httptest.NewServer(e.srv.LANHandler())
	defer lan.Close()
	for _, p := range []string{"/v1/nodes/connect", "/v1/nodes/pair", "/livez", "/downloads/x"} {
		res, err := http.Get(lan.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusNotFound {
			t.Errorf("LAN %s: %d", p, res.StatusCode)
		}
	}
}

// Client addresses are stored truncated: /24 for IPv4, /48 for IPv6, in the audit log and account events.
func TestHostedTruncatesStoredIPs(t *testing.T) {
	e := hostedEnv(t)
	key := e.key("mac", "client", nil, 0)
	e.do("GET", "/v1/models", key, nil, "X-Forwarded-For", "203.0.113.77")
	e.do("GET", "/v1/models", key, nil, "X-Forwarded-For", "2001:db8:1:2:3:4:5:6")
	e.st.Flush()
	rows, _, err := e.st.AuditPage(10, 0, "mac", "")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, r := range rows {
		got[r.IP] = true
	}
	if !got["203.0.113.0/24"] || !got["2001:db8:1::/48"] || got["203.0.113.77"] {
		t.Fatalf("audit IPs %v", got)
	}
	e.srv.adminEvent(0, "test", "198.51.100.200", "")
	ev, _ := e.st.AccountEvents(0, 5)
	if len(ev) == 0 || ev[0].IP != "198.51.100.0/24" {
		t.Fatalf("account event IP %+v", ev)
	}
	// self-hosted: unchanged
	s := newEnv(t, nil)
	k := s.key("mac", "client", nil, 0)
	s.do("GET", "/v1/models", k, nil, "X-Forwarded-For", "203.0.113.77")
	s.st.Flush()
	if rows, _, _ := s.st.AuditPage(10, 0, "mac", ""); len(rows) == 0 || rows[0].IP != "203.0.113.77" {
		t.Fatalf("self-hosted audit IP %+v", rows)
	}
}

// The canary in hosted mode: a plaintext body with a unique marker is refused
// and the marker is in no table and no file of the hub's data directory.
func TestHostedCanary(t *testing.T) {
	e := hostedEnv(t)
	e.node("tv", fakenode.Options{Models: textModel()})
	key := e.key("mac", "client", nil, 0)
	marker := "CANARY-7f3a91c2-payload"
	for _, p := range []string{"/v1/models/stub-text/run", "/openai/v1/embeddings", "/anthropic/v1/messages"} {
		if r := e.do("POST", p, key, []byte(`{"model":"stub-text","input":"`+marker+`"}`), "Content-Type", "text/plain"); r.status != http.StatusPreconditionFailed {
			t.Fatalf("%s: %d", p, r.status)
		}
	}
	e.st.Flush()
	var dbPath string
	_ = e.st.DB().QueryRow(`SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&dbPath)
	dirs := []string{e.cfg.DataDir, filepath.Dir(dbPath)}
	for _, dir := range dirs {
		_ = filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
			if err != nil || fi.IsDir() {
				return nil
			}
			b, _ := os.ReadFile(p)
			if bytes.Contains(b, []byte(marker)) {
				t.Errorf("the marker is in %s", p)
			}
			return nil
		})
	}
}

func decodeB64(s string) ([]byte, error) { return base64.StdEncoding.DecodeString(s) }

// adminDashboard signs in to /admin with the admin key and loads path.
func adminDashboard(t *testing.T, e *env, path string) (int, string) {
	t.Helper()
	b := newBrowser(e)
	_, page, h := b.get("/admin/login")
	b.keepCookies(h)
	st, _, h := b.post("/admin/login", url.Values{"csrf": {csrfOf(t, page)}, "key": {adminKey}})
	if st != 303 {
		t.Fatalf("dashboard login: %d", st)
	}
	b.keepCookies(h)
	st, body, _ := b.get(path)
	return st, body
}

// The account guide's first request (GET /v1/models with a client key) carries no payload, so hosted mode serves it.
func TestHostedListsModels(t *testing.T) {
	e := hostedEnv(t)
	key := e.key("guide", "client", nil, 0)
	if r := e.do("GET", "/v1/models", key, nil); r.status != http.StatusOK {
		t.Fatalf("GET /v1/models in hosted mode: %d %s", r.status, r.body)
	}
}

// Hosted mode with the credits market (docs/CREDITS.md): sealed requests only, on the same hub. Plaintext stays
// refused for every device, a sealed request to another account's shared device is priced from the table, and
// direct tickets never go to a priced device.
func TestHostedCreditsMarket(t *testing.T) {
	e := newEnv(t, func(c *config.Config) {
		h := config.HostedDefaults()
		c.Hosted, c.LAN, c.Audit = true, h.LAN, h.Audit
		c.Market.Enabled, c.Market.PriceTable = true, true
		c.Market.MinPrice, c.Market.MaxPrice, c.Market.FeePercent = 1, 100, 15
		c.Nodes.AllowHTTPSNodes = true
	})
	installMarketLedger(e)
	e.pushTable(exampleTable)
	bob, carol := e.owner("bob"), e.owner("carol")
	bobKey := e.ownerKey("bob-app", "client", bob)
	var seen []protocol.Run
	job, _ := e.sealedNode(carol, "carol.tv", fakenode.Options{Seen: func(r protocol.Run) { seen = append(seen, r) }})
	e.share("carol.tv", "stub-embed")
	e.grant(bob, "10")
	for _, p := range []string{"/v1/models/stub-embed/run", "/v1/embed", "/openai/v1/embeddings"} {
		if r := e.do("POST", p, bobKey, jpegBytes(t), "Content-Type", "image/jpeg"); r.status != http.StatusPreconditionFailed {
			t.Fatalf("plaintext %s: %d %s", p, r.status, r.body)
		}
	}
	if len(seen) != 0 {
		t.Fatal("plaintext reached a device")
	}
	if _, ks, r := e.sealingKeys(bobKey, "stub-embed"); len(ks) != 1 || ks[0].Price["credits"] == nil {
		t.Fatalf("keys: %s", r.body)
	}
	r, a := e.sealedRunTo(bobKey, "stub-embed", "carol.tv", job, 100)
	if r.status != 200 || a["charged"] != 1.0 || len(seen) != 1 || !strings.HasPrefix(seen[0].ContentType, "application/aigw-sealed") {
		t.Fatalf("sealed priced run: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/v1/route", bobKey, []byte(`{"model":"stub-embed"}`)); strings.Contains(string(r.body), `"type":"direct"`) {
		t.Fatalf("priced direct ticket in hosted mode: %s", r.body)
	}
	if _, body := adminDashboard(t, e, "/admin"); !strings.Contains(body, "sealed only, prices per request") {
		t.Fatal("the dashboard does not show the hosted market")
	}
}
