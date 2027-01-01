// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"

	"github.com/coder/websocket"
)

// The test hub trusts 127.0.0.0/8 as its proxy, so a request straight from the test is a LAN client (127.0.0.1)
// and these headers make one arrive through Cloudflare (edge 162.158.0.1 in front of the trusted proxy).
var viaCloudflare = []string{"X-Forwarded-For", "203.0.113.9, 162.158.0.1", "CF-Connecting-IP", "203.0.113.9", "CF-Ray", "8a1b2c3d-AMS"}

// A client on the LAN behind the trusted proxy (e.g. a reverse proxy's LAN frontend): private address, no Cloudflare.
var viaLANProxy = []string{"X-Forwarded-For", "192.168.100.78"}

func (e *env) localKey(name string, local bool) string {
	e.t.Helper()
	_, secret, err := e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: name, Kind: store.KindClient, Local: local})
	if err != nil {
		e.t.Fatal(err)
	}
	return secret
}

func pathOf(t *testing.T, r resp) (string, string) {
	t.Helper()
	return r.header.Get(HeaderPath), r.header.Get(HeaderPathDetail)
}

func TestPathIndicatorRelay(t *testing.T) {
	e := newEnv(t, nil)
	var mu sync.Mutex
	var runPaths []string
	e.node("tv", fakenode.Options{Handle: func(c *websocket.Conn, run protocol.Run) (protocol.Result, bool) {
		mu.Lock()
		runPaths = append(runPaths, run.Path)
		mu.Unlock()
		return protocol.Result{Type: protocol.TypeResult, ID: run.ID, Status: 200,
			Body: json.RawMessage(`{"model":{"id":"stub-embed","version":"1"},"output":{"embedding":[1,0]},"backend":"stub-cpu"}`)}, true
	}})
	key := e.localKey("app", false)
	img := jpegBytes(t)

	// LAN client, node on its LAN link: local, header and native field.
	for _, hdr := range [][]string{nil, viaLANProxy} {
		r := e.do("POST", "/v1/models/stub-embed/run", key, img, hdr...)
		if c, d := pathOf(t, r); r.status != 200 || c != "local" || d != protocol.PathHubLAN || r.json(t)["path"] != protocol.PathHubLAN {
			t.Fatalf("lan %v: %d %s %s %s", hdr, r.status, c, d, r.body)
		}
	}
	// Through Cloudflare: the same node, but via the cloud.
	r := e.do("POST", "/v1/models/stub-embed/run", key, img, viaCloudflare...)
	if c, d := pathOf(t, r); r.status != 200 || c != "cloud" || d != protocol.PathHubPublic || r.json(t)["path"] != protocol.PathHubPublic {
		t.Fatalf("cloudflare: %d %s %s %s", r.status, c, d, r.body)
	}
	// A public client address behind the proxy (no Cloudflare headers) is not local either.
	if c, _ := pathOf(t, e.do("POST", "/v1/models/stub-embed/run", key, img, "X-Forwarded-For", "198.51.100.7")); c != "cloud" {
		t.Fatalf("public client: %s", c)
	}
	// The node is told the path of each job (its dashboard shows Local ✓ / Not on your network).
	mu.Lock()
	got := strings.Join(runPaths, ",")
	mu.Unlock()
	if got != "hub-lan,hub-lan,hub-public,hub-public" {
		t.Fatalf("run frame paths: %s", got)
	}
	// The audit log records the path.
	e.st.Flush()
	entries, _, _ := e.st.AuditPage(10, 0, "app", "")
	var paths []string
	for _, en := range entries {
		paths = append(paths, en.Path)
	}
	if strings.Join(paths, ",") != "hub-public,hub-public,hub-lan,hub-lan" || !entries[3].Local() || entries[0].Local() {
		t.Fatalf("audit paths: %v", paths)
	}
	// The dashboard shows it per request.
	_, d, _ := login(t, e).get("/admin/audit")
	if !strings.Contains(d, "Local ✓") || !strings.Contains(d, "Not on your network") || !strings.Contains(d, "hub-public") {
		t.Fatalf("audit page lacks the path column")
	}
}

func TestLocalOnlyKey(t *testing.T) {
	e := newEnv(t, nil)
	e.node("tv", fakenode.Options{})
	local := e.localKey("home", true)
	img := jpegBytes(t)

	// Fully local: served.
	r := e.do("POST", "/v1/models/stub-embed/run", local, img)
	if c, d := pathOf(t, r); r.status != 200 || c != "local" || d != protocol.PathHubLAN {
		t.Fatalf("local run: %d %s %s %s", r.status, c, d, r.body)
	}
	// Through Cloudflare: refused, with what was missing.
	r = e.do("POST", "/v1/models/stub-embed/run", local, img, viaCloudflare...)
	if r.status != 409 || errCode(t, r) != "not_local" || r.header.Get(HeaderPathMissing) != "client-lan" || r.header.Get(HeaderPath) != "" {
		t.Fatalf("via cloudflare: %d %v %s", r.status, r.header, r.body)
	}
	// A cloudflared tunnel on the LAN (private peer, Cloudflare headers) is not local either.
	if r := e.do("POST", "/v1/models/stub-embed/run", local, img, "CF-Connecting-IP", "203.0.113.9"); r.status != 409 {
		t.Fatalf("tunnel: %d %s", r.status, r.body)
	}

	// A node linked over the public URL: the local key cannot use it, other keys can (via the cloud).
	e2 := newEnv(t, nil)
	e2.node("phone", fakenode.Options{Header: http.Header{"Cf-Ray": {"8a1b2c3d-AMS"}, "X-Forwarded-For": {"203.0.113.50, 162.158.0.1"}}})
	for _, n := range e2.srv.Nodes().Snapshot() {
		if n.Name == "phone" && n.LANLink {
			t.Fatal("node via Cloudflare counted as a LAN link")
		}
	}
	local2, plain := e2.localKey("home", true), e2.localKey("app", false)
	r = e2.do("POST", "/v1/models/stub-embed/run", local2, img)
	if r.status != 409 || errCode(t, r) != "not_local" || r.header.Get(HeaderPathMissing) != "node-lan" ||
		!strings.Contains(string(r.body), "linked to the hub over the LAN") {
		t.Fatalf("public node: %d %v %s", r.status, r.header, r.body)
	}
	r = e2.do("POST", "/v1/models/stub-embed/run", local2, img, viaCloudflare...)
	if r.status != 409 || r.header.Get(HeaderPathMissing) != "client-lan,node-lan" {
		t.Fatalf("both missing: %d %v", r.status, r.header)
	}
	if r := e2.do("POST", "/v1/models/stub-embed/run", plain, img); r.status != 200 || r.header.Get(HeaderPathDetail) != protocol.PathHubPublic {
		t.Fatalf("plain key, public node: %d %v", r.status, r.header)
	}

	// OpenAI embeddings: header only, the body keeps OpenAI's schema.
	body := []byte(`{"model":"stub-embed","input":[{"type":"image_url","image_url":{"url":"data:image/jpeg;base64,` + b64(img) + `"}}]}`)
	r = e.do("POST", "/openai/v1/embeddings", local, body)
	if c, d := pathOf(t, r); r.status != 200 || c != "local" || d != protocol.PathHubLAN || strings.Contains(string(r.body), `"path"`) {
		t.Fatalf("openai embeddings: %d %s %s %s", r.status, c, d, r.body)
	}
	if r := e.do("POST", "/openai/v1/embeddings", local, body, viaCloudflare...); r.status != 409 || errCode(t, r) != "not_local" {
		t.Fatalf("openai embeddings via cloudflare: %d %s", r.status, r.body)
	}
}

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

func TestLocalOnlyNeverUsesCloudProvider(t *testing.T) {
	calls := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"c1","object":"chat.completion","choices":[]}`)
	}))
	defer up.Close()
	e := newEnv(t, func(c *config.Config) {
		c.OpenAI.Providers = []config.Provider{{Name: "up", BaseURL: up.URL + "/v1", TimeoutSec: 30}}
		c.OpenAI.Models = map[string]config.Alias{"small": {Provider: "up", Model: "m"}, "emb": {Provider: "up", Model: "e"}}
	})
	plain, local := e.localKey("app", false), e.localKey("home", true)
	chat := []byte(`{"model":"small","messages":[]}`)
	r := e.do("POST", "/openai/v1/chat/completions", plain, chat)
	if c, d := pathOf(t, r); r.status != 200 || c != "cloud" || d != protocol.PathCloudProvider || calls != 1 {
		t.Fatalf("plain chat: %d %s %s", r.status, c, d)
	}
	r = e.do("POST", "/openai/v1/chat/completions", local, chat) // even from the LAN
	if r.status != 409 || errCode(t, r) != "not_local" || r.header.Get(HeaderPathMissing) != "no-cloud" || calls != 1 {
		t.Fatalf("local chat: %d %v %s calls=%d", r.status, r.header, r.body, calls)
	}
	// An embedding alias with no node behind it would fall back to the provider: never for a local key.
	if r := e.do("POST", "/openai/v1/embeddings", local, []byte(`{"model":"emb","input":"hi"}`)); r.status != 409 || calls != 1 {
		t.Fatalf("local embedding fallback: %d calls=%d", r.status, calls)
	}
	e.st.Flush()
	if en, _, _ := e.st.AuditPage(1, 0, "app", ""); len(en) != 1 || en[0].Path != protocol.PathCloudProvider {
		t.Fatalf("audit: %+v", en)
	}
}

func TestLocalOnlyRoute(t *testing.T) {
	// CF-Connecting-IP is believed from the Cloudflare edge, so the route below comes from the nodes' public IP.
	e := newEnv(t, func(c *config.Config) { c.CloudflareNetworks = []netip.Prefix{netip.MustParsePrefix("162.158.0.0/15")} })
	e.directNode("phone", "", fakenode.Options{Direct: &protocol.Direct{Endpoints: []string{"https://192.168.100.2:9443", "https://203.0.113.2:9443"},
		CertSha256: certA, Subnets: []string{"192.168.100.0/24", "203.0.113.0/24"}}})
	local, plain := e.localKey("home", true), e.localKey("app", false)
	body := `{"model":"stub-embed","client":{"addrs":["192.168.100.78","203.0.113.77"]}}`

	type cand struct{ Type, URL, Path string }
	route := func(key string, hdr ...string) (resp, []cand) {
		r := e.do("POST", "/v1/route", key, []byte(body), hdr...)
		var a struct{ Candidates []cand }
		_ = json.Unmarshal(r.body, &a)
		return r, a.Candidates
	}
	str := func(cs []cand) string {
		var out []string
		for _, c := range cs {
			out = append(out, c.Type+"|"+c.Path+"|"+c.URL)
		}
		return strings.Join(out, ",")
	}
	// A plain key gets every near endpoint and the relay, each with its path.
	if _, cs := route(plain); str(cs) != "direct|direct-lan|https://192.168.100.2:9443,direct|direct-public|https://203.0.113.2:9443,relay|hub-lan|"+e.ts.URL+"/v1/models/stub-embed/run" {
		t.Fatalf("plain: %s", str(cs))
	}
	// Local only, client on the LAN: private endpoints and the (local) relay.
	if _, cs := route(local); str(cs) != "direct|direct-lan|https://192.168.100.2:9443,relay|hub-lan|"+e.ts.URL+"/v1/models/stub-embed/run" {
		t.Fatalf("local from lan: %s", str(cs))
	}
	// Local only, route asked through Cloudflare (from the nodes' public IP, so still the same site): direct
	// LAN endpoints only, no relay.
	if r, cs := route(local, "X-Forwarded-For", "127.0.0.1, 162.158.0.1", "CF-Connecting-IP", "127.0.0.1"); r.status != 200 ||
		str(cs) != "direct|direct-lan|https://192.168.100.2:9443" {
		t.Fatalf("local via cloudflare: %d %s %s", r.status, str(cs), r.body)
	}
	// Nothing local at all: 409 not_local.
	e2 := newEnv(t, nil)
	e2.node("tv", fakenode.Options{})
	l2 := e2.localKey("home", true)
	r := e2.do("POST", "/v1/route", l2, []byte(body), viaCloudflare...)
	if r.status != 409 || errCode(t, r) != "not_local" || r.header.Get(HeaderPathMissing) != "client-lan,direct-lan" {
		t.Fatalf("nothing local: %d %v %s", r.status, r.header, r.body)
	}
}

func TestDirectUsagePath(t *testing.T) {
	if p := directPathOfIP("192.168.100.78"); p != protocol.PathDirectLAN {
		t.Fatal(p)
	}
	if p := directPathOfIP("203.0.113.1"); p != protocol.PathDirectPublic {
		t.Fatal(p)
	}
}

func TestKeyLocalSetting(t *testing.T) {
	e := newEnv(t, nil)
	r := e.do("POST", "/v1/admin/keys", adminKey, []byte(`{"name":"home","local":true}`))
	if r.status != 201 && r.status != 200 {
		t.Fatalf("create: %d %s", r.status, r.body)
	}
	var created struct {
		Key store.Key `json:"key"`
	}
	_ = json.Unmarshal(r.body, &created)
	if !created.Key.Local {
		t.Fatalf("created without local: %s", r.body)
	}
	id := created.Key.ID
	if r := e.do("PATCH", fmt.Sprintf("/v1/admin/keys/%d", id), adminKey, []byte(`{"local":false}`)); r.status != 200 || !strings.Contains(string(r.body), `"local":false`) {
		t.Fatalf("patch off: %d %s", r.status, r.body)
	}
	if r := e.do("PATCH", fmt.Sprintf("/v1/admin/keys/%d", id), adminKey, []byte(`{"local":true}`)); r.status != 200 || !strings.Contains(string(r.body), `"local":true`) {
		t.Fatalf("patch on: %d %s", r.status, r.body)
	}
	if r := e.do("PATCH", fmt.Sprintf("/v1/admin/keys/%d", id), adminKey, []byte(`{"local":"yes"}`)); r.status != 400 {
		t.Fatalf("bad local: %d", r.status)
	}
	// Default off.
	k, _, err := e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: "plain"})
	if err != nil || k.Local {
		t.Fatalf("default: %+v %v", k, err)
	}
}
