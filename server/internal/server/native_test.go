// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"strconv"
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/nodes"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

func TestProbesAndAuthErrors(t *testing.T) {
	e := newEnv(t, nil)
	for _, p := range []string{"/livez", "/readyz"} {
		if r := e.do("GET", p, "", nil); r.status != 200 || string(r.body) != `{"ok":true}` {
			t.Fatalf("%s: %d %s", p, r.status, r.body)
		}
	}
	h := e.do("GET", "/healthz", "", nil).json(t)
	if h["commit"] != "abc123" || h["ok"] != true {
		t.Fatalf("healthz %v", h)
	}
	r := e.do("GET", "/v1/models", "", nil)
	// byte-compatible with the phone hub's ApiError
	if r.status != 401 || string(r.body) != `{"error":{"code":"unauthorized","message":"missing or invalid bearer token"}}` || r.header.Get("WWW-Authenticate") != "Bearer" {
		t.Fatalf("401: %d %s %v", r.status, r.body, r.header)
	}
	if r := e.do("GET", "/v1/models", "sk-aigw-wrong", nil); r.status != 401 {
		t.Fatalf("wrong key: %d", r.status)
	}
	if r := e.do("GET", "/nope", "", nil); r.status != 404 || errCode(t, r) != "not_found" {
		t.Fatalf("unknown path: %d %s", r.status, r.body)
	}
	e.srv.Drain()
	if r := e.do("GET", "/readyz", "", nil); r.status != 503 {
		t.Fatalf("readyz while draining: %d", r.status)
	}
}

func TestNativeAPIThroughNode(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.MaxBodyMB = 1 })
	e.node("tv", fakenode.Options{Name: "Living Room TV"})
	key := e.key("mac", "client", nil, 0)
	img := jpegBytes(t)

	m := e.do("GET", "/v1/models", key, nil).json(t)
	models := m["models"].([]any)
	if len(models) != 1 || m["servedBy"] != "test-hub" {
		t.Fatalf("models %v", m)
	}
	mo := models[0].(map[string]any)
	if mo["id"] != "stub-embed" || mo["location"] != "peer:tv" || mo["state"] != "loaded" || mo["task"] != "image-embedding" {
		t.Fatalf("model %v", mo)
	}
	if r := e.do("GET", "/v1/models/stub-embed", key, nil); r.status != 200 || r.json(t)["location"] != "peer:tv" {
		t.Fatalf("one model: %d %s", r.status, r.body)
	}

	r := e.do("POST", "/v1/models/stub-embed/run", key, img, "Content-Type", "image/jpeg")
	if r.status != 200 {
		t.Fatalf("run: %d %s", r.status, r.body)
	}
	out := r.json(t)
	if out["servedBy"] != "tv" || out["via"] != "test-hub" || out["backend"] != "stub-cpu" {
		t.Fatalf("run answer %v", out)
	}
	// the node's key order survives, with servedBy/via changed in place
	if !bytes.HasPrefix(r.body, []byte(`{"backend":"stub-cpu","model":`)) || !bytes.Contains(r.body, []byte(`"servedBy":"tv","timings":`)) ||
		!bytes.HasSuffix(r.body, []byte(`,"via":"test-hub","path":"hub-lan","price":{"credits":0,"listing":null,"own":true},"charged":0}`)) {
		t.Fatalf("body %s", r.body)
	}
	emb := e.do("POST", "/v1/embed", key, img).json(t)
	if emb["dim"].(float64) != 8 || len(emb["embedding"].([]any)) != 8 {
		t.Fatalf("legacy embed %v", emb)
	}

	cases := []struct {
		name, method, path string
		body               []byte
		status             int
		code               string
	}{
		{"not an image", "POST", "/v1/models/stub-embed/run", []byte("hello world"), 415, "unsupported_media_type"},
		{"empty body", "POST", "/v1/models/stub-embed/run", nil, 411, "length_required"},
		{"too large", "POST", "/v1/models/stub-embed/run", append(append([]byte{}, img...), make([]byte, 2<<20)...), 413, "payload_too_large"},
		{"unknown model", "POST", "/v1/models/nope/run", img, 404, "model_not_found"},
		{"bad id", "GET", "/v1/models/Bad_ID", nil, 404, "not_found"},
		{"wrong method", "GET", "/v1/models/stub-embed/run", nil, 405, "method_not_allowed"},
	}
	for _, c := range cases {
		r := e.do(c.method, c.path, key, c.body)
		if r.status != c.status || errCode(t, r) != c.code {
			t.Errorf("%s: got %d %s", c.name, r.status, r.body)
		}
	}
	if r := e.do("POST", "/v1/models/stub-embed/run", key, img, "X-Gateway-Hop", "2"); r.status != 508 || errCode(t, r) != "loop_detected" {
		t.Fatalf("hop: %d %s", r.status, r.body)
	}

	nodes := e.do("GET", "/v1/nodes", adminKey, nil).json(t)
	n := nodes["nodes"].([]any)[0].(map[string]any)
	if n["name"] != "tv" || n["label"] != "Living Room TV" || n["source"] != "websocket" || n["reachable"] != true {
		t.Fatalf("nodes %v", n)
	}
	if peers := e.do("GET", "/v1/peers", key, nil).json(t); peers["peers"] == nil {
		t.Fatal("legacy /v1/peers key missing")
	}

	// audit: key, model, node, bytes
	e.st.Flush()
	entries, _, _ := e.st.AuditPage(100, 0, "mac", "stub-embed")
	var found bool
	for _, en := range entries {
		if en.Endpoint == "/v1/models/stub-embed/run" && en.Status == 200 && en.Node == "tv" && en.BytesIn == int64(len(img)) && en.BytesOut > 0 {
			found = true
		}
	}
	if !found {
		t.Fatalf("audit entry missing: %+v", entries)
	}
}

func TestScopesRolesAndRateLimit(t *testing.T) {
	e := newEnv(t, nil)
	e.node("tv", fakenode.Options{})
	scoped := e.key("scoped", "client", []string{"clip-*"}, 0)
	if m := e.do("GET", "/v1/models", scoped, nil).json(t); len(m["models"].([]any)) != 0 {
		t.Fatalf("out-of-scope model listed: %v", m)
	}
	if r := e.do("POST", "/v1/models/stub-embed/run", scoped, jpegBytes(t)); r.status != 404 || errCode(t, r) != "model_not_found" {
		t.Fatalf("scope: %d %s", r.status, r.body)
	}
	nodeKey := e.key("box", "node", nil, 0)
	if r := e.do("GET", "/v1/models", nodeKey, nil); r.status != 403 || errCode(t, r) != "forbidden" {
		t.Fatalf("node key on /v1/models: %d", r.status)
	}
	client := e.key("c", "client", nil, 2)
	if r := e.do("GET", "/v1/nodes/connect", client, nil); r.status != 403 {
		t.Fatalf("client on connect: %d", r.status)
	}
	if r := e.do("POST", "/v1/nodes/register", client, []byte("{}")); r.status != 403 {
		t.Fatalf("client on register: %d", r.status)
	}
	r := e.do("GET", "/v1/admin/keys", client, nil)
	if r.status != 429 { // the third request in the minute: the two above counted
		t.Fatalf("want rate_limited, got %d %s", r.status, r.body)
	}
	if errCode(t, r) != "rate_limited" || r.header.Get("Retry-After") == "" {
		t.Fatalf("rate limit answer %s %v", r.body, r.header)
	}
	other := e.key("other", "client", nil, 0)
	if r := e.do("GET", "/v1/admin/keys", other, nil); r.status != 403 {
		t.Fatalf("client on admin: %d", r.status)
	}
}

func TestAdminKeysAPI(t *testing.T) {
	e := newEnv(t, nil)
	r := e.do("POST", "/v1/admin/keys", adminKey, []byte(`{"name":"ha","scopes":["clip-*"],"ratePerMinute":30,"dailyQuota":1000}`))
	if r.status != 201 || r.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("create: %d %s", r.status, r.body)
	}
	m := r.json(t)
	secret := m["secret"].(string)
	k := m["key"].(map[string]any)
	if !strings.HasPrefix(secret, store.SecretPrefix) || k["name"] != "ha" || k["dailyQuota"].(float64) != 1000 {
		t.Fatalf("created %v", m)
	}
	if r := e.do("POST", "/v1/admin/keys", adminKey, []byte(`{"name":"ha"}`)); r.status != 409 {
		t.Fatalf("duplicate: %d", r.status)
	}
	if r := e.do("POST", "/v1/admin/keys", adminKey, []byte(`{"name":"x","bogus":1}`)); r.status != 400 {
		t.Fatalf("unknown field: %d", r.status)
	}
	if r := e.do("GET", "/v1/models", secret, nil); r.status != 200 {
		t.Fatalf("new key rejected: %d", r.status)
	}
	list := e.do("GET", "/v1/admin/keys", adminKey, nil).json(t)["keys"].([]any)
	if len(list) != 1 || strings.Contains(string(e.do("GET", "/v1/admin/keys", adminKey, nil).body), secret) {
		t.Fatal("listing leaks the secret or is wrong")
	}
	id := int(k["id"].(float64))
	if r := e.do("DELETE", "/v1/admin/keys/"+itoa(id), adminKey, nil); r.status != 200 {
		t.Fatalf("revoke: %d %s", r.status, r.body)
	}
	if r := e.do("GET", "/v1/models", secret, nil); r.status != 401 {
		t.Fatalf("revoked key still works: %d", r.status)
	}
	if r := e.do("POST", "/v1/admin/keys/"+itoa(id)+"/revoke", adminKey, nil); r.status != 404 {
		t.Fatalf("double revoke: %d", r.status)
	}
	e.st.Flush()
	if u := e.do("GET", "/v1/admin/usage?days=1", adminKey, nil).json(t); len(u["usage"].([]any)) == 0 {
		t.Fatal("no usage")
	}
	if a := e.do("GET", "/v1/admin/audit?limit=5", adminKey, nil).json(t); a["total"].(float64) < 5 {
		t.Fatalf("audit %v", a)
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

func TestRevokingNodeKeyDisconnects(t *testing.T) {
	e := newEnv(t, nil)
	e.node("tv", fakenode.Options{})
	keys, _ := e.st.ListKeys(false)
	if r := e.do("POST", "/v1/admin/keys/"+itoa(int(keys[0].ID))+"/revoke", adminKey, nil); r.status != 200 {
		t.Fatalf("revoke %d", r.status)
	}
	if e.srv.Nodes().Has("stub-embed") {
		t.Fatal("node still routable after its key was revoked")
	}
}

func TestRegistryEndpointsAndIngest(t *testing.T) {
	e := newEnv(t, nil)
	p50 := 12.5
	e.node("box", fakenode.Options{Device: protocol.Device{Manufacturer: "Acme", Model: "Box 2", SoC: "RK3588", OS: "Android 13", RAMMB: 8192, Accelerators: []string{"npu"}},
		Benchmark: []protocol.BenchResult{{Model: "stub-embed", Version: "1", Backend: "rknn", Status: "works", P50MS: &p50, Notes: "auto"}}})
	client := e.key("c", "client", nil, 0)
	r := e.do("GET", "/v1/registry?device=pixel&status=works", client, nil).json(t)
	if r["count"].(float64) != 3 {
		t.Fatalf("pixel works: %v", r)
	}
	var got map[string]any
	for i := 0; i < 100 && got == nil; i++ {
		res := e.do("GET", "/v1/registry?model=stub-embed", client, nil).json(t)["results"].([]any)
		if len(res) > 0 {
			got = res[0].(map[string]any)
		}
	}
	if got == nil || got["source"] != "auto" || got["submittedBy"] != "box" || got["device"].(map[string]any)["soc"] != "RK3588" {
		t.Fatalf("benchmark not ingested: %v", got)
	}
	body := []byte(`{"model":"yolo11-obb","version":"1","backend":"litert-gpu","status":"tweaks","p50ms":80,"tweaks":"fp16",
		"device":{"manufacturer":"Google","model":"Pixel 7 Pro","soc":"Google Tensor G2","os":"Android"}}`)
	if r := e.do("POST", "/v1/registry/results", client, body); r.status != 403 {
		t.Fatalf("client submit: %d", r.status)
	}
	if r := e.do("POST", "/v1/registry/results", adminKey, body); r.status != 201 {
		t.Fatalf("admin submit: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/v1/registry/results", adminKey, []byte(`{"model":"x","status":"maybe","device":{"manufacturer":"a","model":"b"}}`)); r.status != 400 {
		t.Fatalf("bad status: %d", r.status)
	}
	nodeKey := e.key("box2", "node", nil, 0)
	res := e.do("GET", "/v1/registry?model=yolo11-obb", client, nil).json(t)["results"].([]any)
	if len(res) != 1 || res[0].(map[string]any)["source"] != "manual" || res[0].(map[string]any)["device"].(map[string]any)["name"] != "Google Pixel 7 Pro" {
		t.Fatalf("submitted %v", res)
	}
	// a node key may omit the device only while connected (its hello's device is used); box2 is not connected
	nodeSubmit := []byte(`{"results":[{"model":"stub-embed","version":"1","backend":"cpu","status":"fails","notes":"oom"}]}`)
	if r := e.do("POST", "/v1/registry/results", nodeKey, nodeSubmit); r.status != 400 {
		t.Fatalf("node without connection or device must fail: %d %s", r.status, r.body)
	}
}

func TestMetricsListeners(t *testing.T) {
	e := newEnv(t, nil)
	r := e.do("GET", "/metrics", adminKey, nil)
	if r.status != 200 || !strings.Contains(string(r.body), "aigateway_build_info{version=\"test\",commit=\"abc123\"} 1") {
		t.Fatalf("metrics: %d %s", r.status, r.body)
	}
	e2 := newEnv(t, func(c *config.Config) { c.MetricsAddr = ":0" })
	if r := e2.do("GET", "/metrics", adminKey, nil); r.status != 404 {
		t.Fatalf("public metrics with separate listener: %d", r.status)
	}
	rec := newRecorder()
	e2.srv.MetricsHandler().ServeHTTP(rec, mustReq("GET", "/metrics"))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "aigateway_nodes_online 0") {
		t.Fatalf("metrics listener: %d %s", rec.Code, rec.Body)
	}
}

func TestTrustedProxyIPInAudit(t *testing.T) {
	e := newEnv(t, nil)
	key := e.key("k", "client", nil, 0)
	e.do("GET", "/v1/models", key, nil, "X-Forwarded-For", "198.51.100.23", "CF-Connecting-IP", "203.0.113.1")
	e.st.Flush()
	en, _, _ := e.st.AuditPage(1, 0, "k", "")
	if len(en) != 1 || en[0].IP != "198.51.100.23" {
		t.Fatalf("audit ip %+v (CF header must be ignored without a Cloudflare hop)", en)
	}
	e2 := newEnv(t, func(c *config.Config) { c.TrustedPrefixes = nil })
	k2 := e2.key("k", "client", nil, 0)
	e2.do("GET", "/v1/models", k2, nil, "X-Forwarded-For", "198.51.100.23")
	e2.st.Flush()
	en, _, _ = e2.st.AuditPage(1, 0, "k", "")
	if en[0].IP != "127.0.0.1" {
		t.Fatalf("untrusted peer's XFF believed: %s", en[0].IP)
	}
}

func TestRegisterOverAPIValidates(t *testing.T) {
	e := newEnv(t, nil)
	nodeKey := e.key("tv", "node", nil, 0)
	body := []byte(`{"name":"TV","url":"https://10.9.9.9:9443","certSha256":"` + strings.Repeat("a", 64) + `","callbackToken":"` +
		strings.Repeat("c", 64) + `","models":[]}`)
	r := e.do("POST", "/v1/nodes/register", nodeKey, body)
	if r.status != 400 || !strings.Contains(string(r.body), "host must be the address the node registers from (127.0.0.1)") {
		t.Fatalf("register: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/v1/nodes/register", nodeKey, []byte("not json")); r.status != 400 {
		t.Fatalf("bad json: %d", r.status)
	}
	ok := []byte(`{"name":"TV","url":"https://127.0.0.1:9443","certSha256":"` + strings.Repeat("a", 64) + `","callbackToken":"` +
		strings.Repeat("c", 64) + `","models":[{"id":"yolo","version":"1","task":"image-classification","state":"loaded"}],"version":"0.2-nnapi"}`)
	m := e.do("POST", "/v1/nodes/register", nodeKey, ok).json(t)
	if m["ok"] != true || m["hub"] != "test-hub" || m["node"] != "tv" || m["ttlSeconds"].(float64) != 90 {
		t.Fatalf("register answer %v", m)
	}
	if _, ok := e.do("GET", "/v1/nodes", adminKey, nil).json(t)["nodes"].([]any)[0].(map[string]any)["certSha256"].(string); !ok {
		t.Fatal("registered node without pin")
	}
}

func TestNodesListingIsScopedAndRedacted(t *testing.T) {
	e := newEnv(t, nil)
	e.node("tv", fakenode.Options{Device: protocol.Device{Manufacturer: "TCL", Model: "Smart TV Pro", SoC: "MT9689"},
		Models: []protocol.Model{{ID: "stub-embed", State: "loaded"}, {ID: "private-model", State: "loaded"}}})
	e.node("cam", fakenode.Options{Models: []protocol.Model{{ID: "only-private", State: "loaded"}}})
	scoped := e.key("ha", "client", []string{"stub-*"}, 0)
	r := e.do("GET", "/v1/nodes", scoped, nil)
	body := string(r.body)
	if r.status != 200 || strings.Contains(body, "private-model") || strings.Contains(body, "cam") || strings.Contains(body, "MT9689") ||
		strings.Contains(body, "127.0.0.1") || strings.Contains(body, "certSha256") {
		t.Fatalf("leaky /v1/nodes for a scoped key: %s", body)
	}
	n := r.json(t)["nodes"].([]any)
	if len(n) != 1 || n[0].(map[string]any)["online"] != true || len(n[0].(map[string]any)["models"].([]any)) != 1 {
		t.Fatalf("scoped listing %v", n)
	}
	if peers := string(e.do("GET", "/v1/peers", scoped, nil).body); strings.Contains(peers, "private-model") {
		t.Fatal("/v1/peers alias leaks")
	}
	reader := e.key("ops", "client", []string{"*", ScopeNodesRead}, 0)
	for _, k := range []string{reader, adminKey} {
		if b := string(e.do("GET", "/v1/nodes", k, nil).body); !strings.Contains(b, "MT9689") || !strings.Contains(b, "only-private") {
			t.Fatalf("full view missing details: %s", b)
		}
	}
	all := e.key("all", "client", nil, 0) // "*" alone is not nodes:read
	if b := string(e.do("GET", "/v1/nodes", all, nil).body); strings.Contains(b, "MT9689") || !strings.Contains(b, "only-private") {
		t.Fatalf("'*' key: %s", b)
	}
	if r := e.do("GET", "/metrics", all, nil); r.status != 403 {
		t.Fatalf("public /metrics for a client key: %d", r.status)
	}
	if r := e.do("GET", "/metrics", "", nil); r.status != 401 {
		t.Fatalf("public /metrics unauthenticated: %d", r.status)
	}
}

func TestKeyActive(t *testing.T) {
	e := newEnv(t, nil)
	k, _, _ := e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: "n", Kind: "node"})
	if e.srv.keyActive(k.ID) != nodes.KeyActive || e.srv.keyActive(9999) != nodes.KeyRevoked {
		t.Fatal("keyActive wrong before revoke")
	}
	_ = e.st.RevokeKey(k.ID)
	if e.srv.keyActive(k.ID) != nodes.KeyRevoked {
		t.Fatal("revoked key still active")
	}
}

// The 403 for a node key on another path names every path it may use.
func TestNodeKeyForbiddenNamesItsPaths(t *testing.T) {
	e := newEnv(t, nil)
	r := e.do("GET", "/v1/models", e.key("box", "node", nil, 0), nil)
	if r.status != 403 {
		t.Fatalf("%d %s", r.status, r.body)
	}
	for p := range nodePaths {
		if !strings.Contains(string(r.body), p) {
			t.Errorf("%s is missing: %s", p, r.body)
		}
	}
}
