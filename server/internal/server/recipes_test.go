// SPDX-License-Identifier: Apache-2.0

package server

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/recipe"
	"kinherd.dev/hub/server/internal/signing"
	"kinherd.dev/hub/server/seed"
)

// devKeyID is the key id of the embedded DEV publisher key.
func devKeyID(t *testing.T) string {
	t.Helper()
	k, err := signing.ParsePublic(seed.DevPublisherKey)
	if err != nil {
		t.Fatalf("embedded DEV publisher key is invalid: %v", err)
	}
	return signing.NewKeyring(k).IDs()[0]
}

// publisher makes a test publisher key that the hub trusts.
func publisher(t *testing.T) (ed25519.PrivateKey, func(*config.Config)) {
	t.Helper()
	pub, priv, _ := signing.GenerateKey()
	return priv, func(c *config.Config) { c.PublisherKeys = append(c.PublisherKeys, pub) }
}

func signedRecipe(t *testing.T, priv ed25519.PrivateKey, y string) []byte {
	t.Helper()
	b, _, err := recipe.SignDocument([]byte(y), priv)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// pkgFiles is a signed package: manifest.json + model.tflite.
func pkgFiles(t *testing.T, priv ed25519.PrivateKey, id, version string, model []byte) map[string][]byte {
	t.Helper()
	sum := sha256.Sum256(model)
	m := map[string]any{"schema": 1, "id": id, "version": version, "task": "image-embedding", "file": "model.tflite",
		"sha256": hex.EncodeToString(sum[:]), "runtime": "litert", "accelerators": []any{"npu", "cpu"}, "memoryMB": 40,
		"input":  map[string]any{"kind": "image", "size": 224, "preprocess": "center-crop", "layout": "NHWC", "dtype": "uint8"},
		"output": map[string]any{"kind": "embedding", "dim": 768}}
	doc, _ := signing.Normalize(m)
	if priv != nil {
		_, _ = signing.Sign(doc.(map[string]any), priv)
	}
	b, _ := json.Marshal(doc)
	return map[string][]byte{"manifest.json": b, "model.tflite": model}
}

func tarBytes(files map[string][]byte) []byte {
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for n, c := range files {
		_ = tw.WriteHeader(&tar.Header{Name: n, Mode: 0o644, Size: int64(len(c)), Typeflag: tar.TypeReg})
		_, _ = tw.Write(c)
	}
	_ = tw.Close()
	return b.Bytes()
}

func multipartBody(t *testing.T, fields [][2]string, files map[string][]byte, field string) ([]byte, string) {
	t.Helper()
	var b bytes.Buffer
	mw := multipart.NewWriter(&b)
	for _, f := range fields {
		_ = mw.WriteField(f[0], f[1])
	}
	for n, c := range files {
		w, _ := mw.CreateFormFile(field, n)
		_, _ = w.Write(c)
	}
	_ = mw.Close()
	return b.Bytes(), mw.FormDataContentType()
}

func TestPairing(t *testing.T) {
	// The DEV key is off by default: a new hub offers no publisher key until one is configured.
	if config.Default().Trust.DevKey {
		t.Fatal("trust.devKey is on by default")
	}
	if r := newEnv(t, nil).do("POST", "/v1/admin/pairings", adminKey, nil); r.status != 201 || !strings.Contains(string(r.body), `\"publishers\":[]`) {
		t.Fatalf("a default hub offers publisher keys: %d %s", r.status, r.body)
	}
	e := newEnv(t, func(c *config.Config) { c.Trust.DevKey = true }) // explicit opt-in (AIGW_TRUST_DEV_KEY=true)
	r := e.do("POST", "/v1/admin/pairings", adminKey, []byte(`{"name":"tv","ttlMin":15}`))
	if r.status != 201 {
		t.Fatalf("create: %d %s", r.status, r.body)
	}
	var pc struct {
		Code, QR  string
		ExpiresAt time.Time
	}
	_ = json.Unmarshal(r.body, &pc)
	var qr struct {
		V          int
		Hub, Code  string
		Publishers []string
	}
	if err := json.Unmarshal([]byte(pc.QR), &qr); err != nil || qr.V != 1 || qr.Code != pc.Code || qr.Hub != e.ts.URL || len(pc.Code) != 8 ||
		len(qr.Publishers) != 1 || qr.Publishers[0] != devKeyID(t) || strings.Contains(pc.QR, "hubCertSha256") ||
		time.Until(pc.ExpiresAt) < 14*time.Minute {
		t.Fatalf("pairing: %+v %+v", pc, qr)
	}
	client := e.key("mac", "client", nil, 0)
	if r := e.do("POST", "/v1/admin/pairings", client, []byte(`{}`)); r.status != 403 {
		t.Fatalf("client key created a pairing: %d", r.status)
	}
	body := `{"code":"` + strings.ToLower(pc.Code[:4]) + "-" + pc.Code[4:] + `","name":"Living room TV","device":{"manufacturer":"TCL","model":"Smart TV Pro"}}`
	r = e.do("POST", "/v1/nodes/pair", "", []byte(body))
	if r.status != 201 {
		t.Fatalf("pair: %d %s", r.status, r.body)
	}
	var paired struct{ NodeToken, Name, HubName, WsUrl string }
	_ = json.Unmarshal(r.body, &paired)
	if !strings.HasPrefix(paired.NodeToken, "sk-aigw-") || paired.Name != "tv" || paired.HubName != "test-hub" ||
		paired.WsUrl != strings.Replace(e.ts.URL, "http://", "ws://", 1)+"/v1/nodes/connect" {
		t.Fatalf("paired: %+v", paired)
	}
	if r := e.do("POST", "/v1/nodes/pair", "", []byte(body)); r.status != 403 {
		t.Fatalf("code reused: %d", r.status)
	}
	// The new token is a node key: it connects, and it cannot do client things.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = fakenode.Run(ctx, fakenode.Options{HubURL: e.ts.URL, Token: paired.NodeToken}) }()
	for i := 0; i < 300 && !e.srv.Nodes().Has("stub-embed"); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if snap := e.srv.Nodes().Snapshot(); len(snap) != 1 || snap[0].Name != "tv" {
		t.Fatalf("paired node not online: %+v", snap)
	}
	if r := e.do("GET", "/v1/models", paired.NodeToken, nil); r.status != 403 {
		t.Fatalf("node token used as client: %d", r.status)
	}
	if r := e.do("POST", "/v1/admin/approvals/"+strconv.FormatInt(e.srv.Nodes().Snapshot()[0].KeyID, 10)+"/approve", adminKey, nil); r.status != 200 {
		t.Fatalf("approve: %d", r.status)
	}
	if r := e.do("GET", "/v1/publishers", paired.NodeToken, nil); r.status != 200 || !strings.Contains(string(r.body), seed.DevPublisherKey[:20]) {
		t.Fatalf("publishers: %d %s", r.status, r.body)
	}
	if r := e.do("GET", "/v1/publishers", client, nil); r.status != 403 {
		t.Fatalf("node token used as client: %d", r.status)
	}
	// Unnamed pairing: the node's requested name, sanitised, made unique.
	r = e.do("POST", "/v1/admin/pairings", adminKey, nil)
	_ = json.Unmarshal(r.body, &pc)
	r = e.do("POST", "/v1/nodes/pair", "", []byte(`{"code":"`+pc.Code+`","name":"tv"}`))
	_ = json.Unmarshal(r.body, &paired)
	if r.status != 201 || paired.Name != "tv-2" {
		t.Fatalf("unnamed pairing: %d %s", r.status, r.body)
	}
	ls := e.do("GET", "/v1/admin/pairings", adminKey, nil)
	if ls.status != 200 || strings.Contains(string(ls.body), pc.Code) || !strings.Contains(string(ls.body), `"nodeName":"tv-2"`) {
		t.Fatalf("list leaks codes or misses result: %s", ls.body)
	}
	if r := e.do("POST", "/v1/admin/pairings", adminKey, []byte(`{"ttlMin":100000}`)); r.status != 400 {
		t.Fatalf("ttl too long: %d", r.status)
	}
}

func TestPairingPayloadCertPin(t *testing.T) {
	_, trust := publisher(t)
	pin := strings.Repeat("ab", 32)
	e := newEnv(t, func(c *config.Config) { trust(c); c.Pairing.HubCertSha256 = pin; c.PublicBase = "https://ai.example" })
	r := e.do("POST", "/v1/admin/pairings", adminKey, nil)
	var pc struct{ QR string }
	_ = json.Unmarshal(r.body, &pc)
	var qr struct {
		Hub, HubCertSha256 string
		Publishers         []string
	}
	_ = json.Unmarshal([]byte(pc.QR), &qr)
	if qr.Hub != "https://ai.example" || qr.HubCertSha256 != pin || len(qr.Publishers) != 1 { // the configured key, not DEV
		t.Fatalf("payload: %s", pc.QR)
	}
}

func TestPairingExpiryAndRateLimit(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.Pairing.AttemptsPer10Min = 3 })
	p, code, _ := e.st.CreatePairing(e.cfg.KeyPepper, "late", -time.Second)
	_ = p
	if r := e.do("POST", "/v1/nodes/pair", "", []byte(`{"code":"`+code+`"}`)); r.status != 403 {
		t.Fatalf("expired code: %d", r.status)
	}
	e.do("POST", "/v1/nodes/pair", "", []byte(`{"code":"AAAAAAAA"}`))
	if r := e.do("POST", "/v1/nodes/pair", "", []byte(`not json`)); r.status != 400 {
		t.Fatalf("bad body: %d", r.status)
	}
	if r := e.do("POST", "/v1/nodes/pair", "", []byte(`{"code":"AAAAAAAA"}`)); r.status != 429 || r.header.Get("Retry-After") == "" {
		t.Fatalf("4th attempt: %d", r.status)
	}
	if r := e.do("GET", "/v1/nodes/pair", "", nil); r.status != 405 && r.status != 429 {
		t.Fatalf("GET pair: %d", r.status)
	}
}

func TestPackagesAPI(t *testing.T) {
	priv, trust := publisher(t)
	e := newEnv(t, trust)
	model := bytes.Repeat([]byte("0123456789"), 5000)
	files := pkgFiles(t, priv, "mobilenet-v2-int8", "1", model)
	r := e.do("POST", "/v1/admin/packages", adminKey, tarBytes(files), "Content-Type", "application/x-tar")
	if r.status != 201 {
		t.Fatalf("upload: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/v1/admin/packages", adminKey, tarBytes(files)); r.status != 409 {
		t.Fatalf("duplicate: %d", r.status)
	}
	if r := e.do("POST", "/v1/admin/packages", adminKey, tarBytes(pkgFiles(t, nil, "unsigned", "1", model))); r.status != 403 {
		t.Fatalf("unsigned: %d %s", r.status, r.body)
	}
	_, stranger, _ := signing.GenerateKey()
	if r := e.do("POST", "/v1/admin/packages", adminKey, tarBytes(pkgFiles(t, stranger, "stranger", "1", model))); r.status != 403 {
		t.Fatalf("untrusted signer: %d", r.status)
	}
	bad := pkgFiles(t, priv, "bad", "1", model)
	bad["model.tflite"] = []byte("swapped")
	if r := e.do("POST", "/v1/admin/packages", adminKey, tarBytes(bad)); r.status != 400 || !strings.Contains(string(r.body), "sha256") {
		t.Fatalf("sha mismatch: %d %s", r.status, r.body)
	}
	// multipart upload of the plain files
	mb, ct := multipartBody(t, nil, pkgFiles(t, priv, "efficientnet-lite4-int8", "1.0.0", []byte("lite4")), "files")
	if r := e.do("POST", "/v1/admin/packages", adminKey, mb, "Content-Type", ct); r.status != 201 {
		t.Fatalf("multipart: %d %s", r.status, r.body)
	}

	node := e.key("tv", "node", nil, 0)
	client := e.key("mac", "client", nil, 0)
	r = e.do("GET", "/v1/packages", node, nil)
	var list struct {
		Packages []struct {
			ID, Version string
			URLs        map[string]string
			Files       []struct{ Name, SHA256 string }
		}
	}
	_ = json.Unmarshal(r.body, &list)
	if r.status != 200 || len(list.Packages) != 2 || list.Packages[1].URLs["model.tflite"] != "/v1/packages/mobilenet-v2-int8/1/model.tflite" {
		t.Fatalf("list: %d %s", r.status, r.body)
	}
	if r := e.do("GET", "/v1/packages", client, nil); r.status != 403 {
		t.Fatalf("client listed packages: %d", r.status)
	}
	if r := e.do("GET", "/v1/packages", adminKey, nil); r.status != 200 {
		t.Fatalf("admin list: %d", r.status)
	}
	sum := sha256.Sum256(model)
	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	path := "/v1/packages/mobilenet-v2-int8/1/model.tflite"
	r = e.do("GET", path, node, nil)
	if r.status != 200 || !bytes.Equal(r.body, model) || r.header.Get("ETag") != etag || r.header.Get("Accept-Ranges") != "bytes" {
		t.Fatalf("download: %d %v", r.status, r.header)
	}
	r = e.do("GET", path, node, nil, "Range", "bytes=10-19")
	if r.status != 206 || string(r.body) != "0123456789" || r.header.Get("Content-Range") != "bytes 10-19/50000" {
		t.Fatalf("range: %d %q %v", r.status, r.body, r.header)
	}
	if r := e.do("GET", path, node, nil, "If-None-Match", etag); r.status != 304 {
		t.Fatalf("if-none-match: %d", r.status)
	}
	if r := e.do("GET", path, node, nil, "Range", "bytes=0-4", "If-Range", `"stale"`); r.status != 200 || len(r.body) != len(model) {
		t.Fatalf("if-range mismatch must send the whole file: %d", r.status)
	}
	if r := e.do("HEAD", "/v1/packages/mobilenet-v2-int8/1/manifest.json", node, nil); r.status != 200 || r.header.Get("Content-Type") != "application/json" {
		t.Fatalf("manifest head: %d %v", r.status, r.header)
	}
	for _, p := range []string{"/v1/packages/mobilenet-v2-int8/1/.index.json", "/v1/packages/mobilenet-v2-int8/2/model.tflite", "/v1/packages/a/b/c/d", "/v1/packages/mobilenet-v2-int8/1/..%2F..%2Fhub.db"} {
		if r := e.do("GET", p, node, nil); r.status != 404 {
			t.Errorf("%s: %d", p, r.status)
		}
	}
	if r := e.do("GET", path, adminKey, nil); r.status != 403 {
		t.Fatalf("admin downloaded a file: %d", r.status)
	}
	if r := e.do("GET", path, client, nil); r.status != 403 {
		t.Fatalf("client downloaded a file: %d", r.status)
	}
	if r := e.do("DELETE", "/v1/admin/packages/mobilenet-v2-int8/1", adminKey, nil); r.status != 200 {
		t.Fatalf("delete: %d", r.status)
	}
	if r := e.do("GET", path, node, nil); r.status != 404 {
		t.Fatalf("after delete: %d", r.status)
	}
}

const tvDeviceOS = "Android 14 (API 34)"

func tvDevice() protocol.Device {
	return protocol.Device{Manufacturer: "TCL", Model: "Smart TV Pro", SoC: "mt5879", OS: tvDeviceOS, RAMMB: 2458, Accelerators: []string{"npu", "cpu"},
		ABI: protocol.StringList{"armeabi-v7a"}, OSVersion: "14", SDKInt: 34}
}

func recipeIDs(t *testing.T, rs protocol.Recipes) []string {
	t.Helper()
	var ids []string
	for _, raw := range rs.Recipes {
		var r struct {
			ID        string
			Version   int
			Signature *signing.Signature
		}
		if err := json.Unmarshal(raw, &r); err != nil || r.Signature == nil {
			t.Fatalf("pushed recipe is not a signed document: %s", raw)
		}
		ids = append(ids, r.ID)
	}
	return ids
}

func TestRecipesPushStatusAndPublic(t *testing.T) {
	priv, trust := publisher(t)
	e := newEnv(t, func(c *config.Config) { trust(c); trustSeedKeys(c) }) // the seed recipes are pushed only when their key is trusted
	frames := make(chan protocol.Recipes, 8)
	e.node("living-room", fakenode.Options{Device: tvDevice(), OnRecipes: func(rs protocol.Recipes) []protocol.RecipeStatus {
		frames <- rs
		var out []protocol.RecipeStatus
		if len(rs.Recipes) > 0 {
			var r struct {
				ID      string
				Version int
			}
			_ = json.Unmarshal(rs.Recipes[0], &r)
			out = append(out, protocol.RecipeStatus{Recipe: r.ID, Version: r.Version, Status: "applied", Notes: "p50 31 ms"})
		}
		return out
	}})
	next := func() protocol.Recipes {
		t.Helper()
		select {
		case rs := <-frames:
			return rs
		case <-time.After(5 * time.Second):
			t.Fatal("no recipes frame")
		}
		return protocol.Recipes{}
	}
	first := next()
	if ids := recipeIDs(t, first); len(ids) != 1 || ids[0] != "tcl-smart-tv-pro-mt9689" {
		t.Fatalf("pushed after hello: %v", ids)
	}
	// The pushed seed recipe verifies with a seed key as sent (canonical JSON).
	if _, err := seedKeyring().VerifyJSON(first.Recipes[0]); err != nil {
		t.Fatalf("pushed recipe signature: %v", err)
	}
	waitApplied := func(id string, n int) {
		t.Helper()
		for i := 0; i < 300; i++ {
			if st, _ := e.st.RecipeStats(); st[id] != nil && st[id].Applied == n {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("recipeStatus for %s not recorded", id)
	}
	waitApplied("tcl-smart-tv-pro-mt9689", 1)

	// Upload a more specific recipe: it is stored and pushed at once, best match first.
	specific := `schema: 1
id: tcl-tv-lite4-fast
version: 3
title: TCL TV, faster lite4
match: {manufacturer: TCL, model: Smart TV Pro, soc: [mt5879], os: {android: ">=14", sdk: ">=34"}, abi: [armeabi-v7a], minRamMB: 2000}
node: {adapter: android, flavor: nnapi, config: {listen: false}}
models: [{id: efficientnet-lite4-int8, version: 1.0.0, nnapiAccelerator: mtk-mdla_shim, tweaks: {mmapModel: true, numThreads: 2}}]
verify: {benchmark: {model: efficientnet-lite4-int8, expect: {p50InvokeMs: "<30"}}}
author: test
`
	body := signedRecipe(t, priv, specific)
	r := e.do("POST", "/v1/admin/recipes", adminKey, body, "Content-Type", "application/yaml")
	if r.status != 201 || !strings.Contains(string(r.body), `"pushedTo":1`) {
		t.Fatalf("upload: %d %s", r.status, r.body)
	}
	if ids := recipeIDs(t, next()); len(ids) != 2 || ids[0] != "tcl-tv-lite4-fast" {
		t.Fatalf("after upload: %v", ids)
	}
	waitApplied("tcl-tv-lite4-fast", 1)
	if r := e.do("POST", "/v1/admin/recipes", adminKey, body); r.status != 409 {
		t.Fatalf("duplicate: %d", r.status)
	}
	if r := e.do("POST", "/v1/admin/recipes", adminKey, []byte(specific)); r.status != 403 {
		t.Fatalf("unsigned: %d %s", r.status, r.body)
	}
	_, stranger, _ := signing.GenerateKey()
	if r := e.do("POST", "/v1/admin/recipes", adminKey, signedRecipe(t, stranger, specific)); r.status != 403 {
		t.Fatalf("untrusted: %d", r.status)
	}
	if r := e.do("POST", "/v1/admin/recipes", adminKey, []byte(strings.Replace(string(body), "<30", "<20", 1))); r.status != 403 {
		t.Fatalf("tampered: %d", r.status)
	}
	if r := e.do("POST", "/v1/admin/recipes", adminKey, signedRecipe(t, priv, "schema: 1\nid: x\n")); r.status != 400 {
		t.Fatalf("invalid: %d", r.status)
	}

	// Node and admin match endpoints.
	node := e.key("other-node", "node", nil, 0)
	r = e.do("GET", "/v1/recipes/match?manufacturer=Google&model=Pixel+7+Pro&soc=Google+GS201&abi=arm64-v8a&os=Android+16+(API+36)", node, nil)
	var m struct {
		Recipes []json.RawMessage
		Matches []struct {
			ID, Flavor string
			Score      int
		}
	}
	_ = json.Unmarshal(r.body, &m)
	if r.status != 200 || len(m.Matches) != 1 || m.Matches[0].ID != "google-pixel-7-pro" || m.Matches[0].Flavor != "litert2" || len(m.Recipes) != 1 {
		t.Fatalf("node match: %d %s", r.status, r.body)
	}
	dev, _ := json.Marshal(map[string]any{"device": tvDevice()})
	r = e.do("POST", "/v1/admin/recipes/match", adminKey, dev)
	_ = json.Unmarshal(r.body, &m)
	if r.status != 200 || len(m.Matches) != 2 || m.Matches[0].ID != "tcl-tv-lite4-fast" || m.Matches[0].Score <= m.Matches[1].Score {
		t.Fatalf("admin match: %s", r.body)
	}
	if r := e.do("GET", "/v1/recipes/match", e.key("mac", "client", nil, 0), nil); r.status != 403 {
		t.Fatalf("client match: %d", r.status)
	}

	// Public registry: verified-on counts, no private data.
	r = e.do("GET", "/public/v1/registry/recipes", "", nil)
	var pub struct {
		Recipes []struct {
			ID         string
			VerifiedOn int
			Devices    []map[string]any `json:"verifiedDevices"`
		}
	}
	_ = json.Unmarshal(r.body, &pub)
	if r.status != 200 || strings.Contains(string(r.body), "living-room") || strings.Contains(string(r.body), "127.0.0.1") || len(pub.Recipes) != 3 {
		t.Fatalf("public recipes: %d %s", r.status, r.body)
	}
	for _, x := range pub.Recipes {
		if strings.HasPrefix(x.ID, "tcl") && (x.VerifiedOn != 1 || len(x.Devices) != 1 || x.Devices[0]["model"] != "Smart TV Pro") {
			t.Fatalf("verified on: %+v", x)
		}
	}
	// Admin listing and detail.
	r = e.do("GET", "/v1/admin/recipes", adminKey, nil)
	if r.status != 200 || !strings.Contains(string(r.body), `"verifiedOn":1`) {
		t.Fatalf("admin list: %s", r.body)
	}
	if r := e.do("GET", "/v1/admin/recipes/tcl-tv-lite4-fast", adminKey, nil); r.status != 200 || !strings.Contains(string(r.body), `"living-room"`) {
		t.Fatalf("admin detail: %d %s", r.status, r.body)
	}
	// Deleting pushes again.
	if r := e.do("DELETE", "/v1/admin/recipes/tcl-tv-lite4-fast", adminKey, nil); r.status != 200 {
		t.Fatalf("delete: %d", r.status)
	}
	if ids := recipeIDs(t, next()); len(ids) != 1 || ids[0] != "tcl-smart-tv-pro-mt9689" {
		t.Fatalf("after delete: %v", ids)
	}
}

// login signs a browser in to the dashboard.
func login(t *testing.T, e *env) *browser {
	t.Helper()
	b := newBrowser(e)
	_, page, h := b.get("/admin/login")
	b.keepCookies(h)
	st, _, h := b.post("/admin/login", url.Values{"csrf": {csrfOf(t, page)}, "key": {adminKey}})
	if st != 303 {
		t.Fatalf("login: %d", st)
	}
	b.keepCookies(h)
	return b
}

func (b *browser) postMultipart(path string, body []byte, ct string) (int, string) {
	b.t.Helper()
	req, _ := http.NewRequest("POST", b.e.ts.URL+path, bytes.NewReader(body))
	req.Header.Set("Content-Type", ct)
	res, err := b.c.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer res.Body.Close()
	out, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(out)
}

// While the recipes cannot be read, a node is sent no list and a question for it gets an error: an empty list would tell
// the node that the hub has none, and it would drop what it still has to apply.
func TestUnreadableRecipesAreNotAnEmptyList(t *testing.T) {
	e := newEnv(t, trustSeedKeys)
	frames := make(chan protocol.Recipes, 8)
	e.node("living-room", fakenode.Options{Device: tvDevice(), OnRecipes: func(rs protocol.Recipes) []protocol.RecipeStatus {
		frames <- rs
		return nil
	}})
	if first := <-frames; len(first.Recipes) != 1 {
		t.Fatalf("%d recipes after the welcome", len(first.Recipes))
	}
	rename := func(from, to string) {
		t.Helper()
		if _, err := e.st.DB().Exec("ALTER TABLE " + from + " RENAME TO " + to); err != nil {
			t.Fatal(err)
		}
		e.srv.recipesChanged()
	}
	n := e.srv.nodes.WSNodes()[0]
	node := e.key("other-node", "node", nil, 0)
	const match = "/v1/recipes/match?manufacturer=TCL&model=Smart+TV+Pro"
	rename("recipes", "recipes_away")
	e.srv.pushRecipes(n)
	if r := e.do("GET", match, node, nil); r.status != 500 {
		t.Errorf("match while the recipes cannot be read: %d %s", r.status, r.body)
	}
	rename("recipes_away", "recipes")
	e.srv.pushRecipes(n)
	if next := <-frames; len(next.Recipes) != 1 { // frames arrive in order: an empty one would be first
		t.Errorf("the next frame has %d recipes, want 1", len(next.Recipes))
	}
	if r := e.do("GET", match, node, nil); r.status != 200 {
		t.Errorf("match afterwards: %d %s", r.status, r.body)
	}
}

// Recipes that cannot be read at a node's welcome reach it on the same connection once they can be read.
func TestUnreadableRecipesAreSentLater(t *testing.T) {
	e := newEnv(t, trustSeedKeys)
	e.srv.recipeRetry = 20 * time.Millisecond
	rename := func(from, to string) {
		t.Helper()
		if _, err := e.st.DB().Exec("ALTER TABLE " + from + " RENAME TO " + to); err != nil {
			t.Fatal(err)
		}
		e.srv.recipesChanged()
	}
	rename("recipes", "recipes_away")
	frames := make(chan protocol.Recipes, 8)
	e.node("living-room", fakenode.Options{Device: tvDevice(), OnRecipes: func(rs protocol.Recipes) []protocol.RecipeStatus {
		frames <- rs
		return nil
	}})
	n := e.srv.nodes.WSNodes()[0]
	owed := func() bool { n.PushMu.Lock(); defer n.PushMu.Unlock(); return n.RecipesOwed }
	waitFor(t, "the failed read", owed)
	time.Sleep(50 * time.Millisecond) // the first tries fail too
	rename("recipes_away", "recipes")
	select {
	case rs := <-frames:
		if len(rs.Recipes) != 1 {
			t.Errorf("%d recipes, want 1", len(rs.Recipes))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the node never got its recipes")
	}
	waitFor(t, "the end of the tries", func() bool { return !owed() })
	select {
	case <-frames:
		t.Error("sent again without a reason")
	case <-time.After(200 * time.Millisecond):
	}
	if ns := e.srv.nodes.WSNodes(); len(ns) != 1 || ns[0] != n {
		t.Error("the node reconnected")
	}
}

// A list is built only when the one before it is out, so an older list never arrives after a newer one.
func TestListsOfANodeGoOutInTurn(t *testing.T) {
	priv, trust := publisher(t)
	e := newEnv(t, trust)
	frames := make(chan protocol.Recipes, 8)
	e.node("living-room", fakenode.Options{Device: tvDevice(), OnRecipes: func(rs protocol.Recipes) []protocol.RecipeStatus {
		frames <- rs
		return nil
	}})
	next := func(want int) {
		t.Helper()
		select {
		case rs := <-frames:
			if len(rs.Recipes) != want {
				t.Errorf("a list of %d recipes, want %d", len(rs.Recipes), want)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no recipes frame")
		}
	}
	next(0) // after the welcome
	n := e.srv.nodes.WSNodes()[0]
	n.PushMu.Lock() // as while an earlier list is on its way
	for _, id := range []string{"one", "two"} {
		body := signedRecipe(t, priv, "schema: 1\nid: "+id+"\nversion: 1\ntitle: T\nmatch: {manufacturer: TCL}\nnode: {adapter: android}\n")
		if r := e.do("POST", "/v1/admin/recipes", adminKey, body); r.status != 201 {
			t.Fatalf("upload %s: %d %s", id, r.status, r.body)
		}
	}
	e.srv.pushTrustAll()
	e.srv.pushRevocationsAll()
	select {
	case rs := <-frames:
		t.Errorf("%d recipes sent before the list ahead of them was out", len(rs.Recipes))
	case <-time.After(200 * time.Millisecond):
	}
	n.PushMu.Unlock()
	for range 4 {
		next(2) // the newest list each time
	}
}

// Two changes in quick succession: the node's last list is the one without the deleted recipe. The recipe is large, so
// the push of the upload takes longer than that of the delete.
func TestLastRecipesPushIsTheNewest(t *testing.T) {
	priv, trust := publisher(t)
	e := newEnv(t, trust)
	frames := make(chan protocol.Recipes, 8)
	e.node("living-room", fakenode.Options{Device: tvDevice(), OnRecipes: func(rs protocol.Recipes) []protocol.RecipeStatus {
		frames <- rs
		return nil
	}})
	next := func() []string {
		t.Helper()
		select {
		case rs := <-frames:
			return recipeIDs(t, rs)
		case <-time.After(5 * time.Second):
			t.Fatal("no recipes frame")
		}
		return nil
	}
	if ids := next(); len(ids) != 0 {
		t.Fatalf("after the welcome: %v", ids)
	}
	body := signedRecipe(t, priv, `schema: 1
id: short-lived
version: 1
title: Short-lived
match: {manufacturer: TCL}
node: {adapter: android}
models: [{id: efficientnet-lite4-int8, version: 1.0.0}]
knownIssues: [`+strings.Repeat("a known issue, ", 3000)+`]
`)
	for i := range 40 {
		if _, _, err := e.srv.addRecipe(body, false); err != nil {
			t.Fatal(err)
		}
		if n, err := e.srv.deleteRecipe("short-lived", 0); err != nil || n != 1 {
			t.Fatalf("delete: %d %v", n, err)
		}
		if first, last := next(), next(); len(last) != 0 {
			t.Fatalf("round %d: the last list after the delete is %v (the one before: %v)", i, last, first)
		}
	}
}

func TestDashboardDevicesRecipesPackages(t *testing.T) {
	priv, trust := publisher(t)
	e := newEnv(t, trust)
	b := login(t, e)

	st, page, _ := b.get("/admin/devices/add")
	if st != 200 || !strings.Contains(page, "New pairing code") {
		t.Fatalf("add device page: %d", st)
	}
	csrf := csrfOf(t, page)
	st, page, _ = b.post("/admin/devices/add", url.Values{"csrf": {csrf}, "name": {"tv"}, "ttl": {"15"}})
	if st != 200 || !strings.Contains(page, "<svg") || !strings.Contains(page, `<path fill="#000" d="M`) || !strings.Contains(page, "&#34;v&#34;:1") {
		t.Fatalf("pairing page: %d\n%s", st, page)
	}

	// Recipe upload (multipart, csrf first), then the list and the detail page.
	rb, ct := multipartBody(t, [][2]string{{"csrf", csrf}, {"yaml", string(signedRecipe(t, priv, `schema: 1
id: dash-recipe
version: 1
title: From the dashboard
match: {model: Box}
node: {adapter: linux}
`))}}, nil, "file")
	if st, page := b.postMultipart("/admin/recipes", rb, ct); st != 200 || !strings.Contains(page, "Stored dash-recipe v1") {
		t.Fatalf("recipe upload: %d\n%s", st, page)
	}
	bad, ct2 := multipartBody(t, [][2]string{{"yaml", "x"}, {"csrf", csrf}}, nil, "file")
	if st, _ := b.postMultipart("/admin/recipes", bad, ct2); st != 403 {
		t.Fatalf("multipart without leading csrf: %d", st)
	}
	if st, page, _ := b.get("/admin/recipes"); st != 200 || !strings.Contains(page, "tcl-smart-tv-pro-mt9689") || !strings.Contains(page, "dash-recipe") {
		t.Fatalf("recipes page: %d", st)
	}
	if st, page, _ := b.get("/admin/recipes/tcl-smart-tv-pro-mt9689"); st != 200 || !strings.Contains(page, "mtk-mdla_shim") {
		t.Fatalf("recipe page: %d", st)
	}
	if st, _, _ := b.post("/admin/recipes/dash-recipe/delete", url.Values{"csrf": {csrf}}); st != 303 {
		t.Fatalf("recipe delete: %d", st)
	}

	// Package upload as files, then delete.
	pb, ct3 := multipartBody(t, [][2]string{{"csrf", csrf}}, pkgFiles(t, priv, "dash-model", "2", []byte("weights")), "files")
	if st, page := b.postMultipart("/admin/packages", pb, ct3); st != 200 || !strings.Contains(page, "Stored dash-model 2") {
		t.Fatalf("package upload: %d\n%s", st, page)
	}
	if st, page, _ := b.get("/admin/packages"); st != 200 || !strings.Contains(page, "dash-model") {
		t.Fatalf("packages page: %d", st)
	}
	if st, _, _ := b.post("/admin/packages/dash-model/2/delete", url.Values{"csrf": {csrf}}); st != 303 {
		t.Fatalf("package delete: %d", st)
	}
	if list, _ := e.srv.pkgs.List(); len(list) != 0 {
		t.Fatal("package not deleted")
	}
}

// The dashboard labels the DEV key wherever it lists trusted keys, and warns while it is trusted.
func TestDashboardDevKeyLabel(t *testing.T) {
	for _, on := range []bool{false, true} {
		e := newEnv(t, func(c *config.Config) { c.Trust.DevKey = on })
		b := login(t, e)
		for _, path := range []string{"/admin/", "/admin/recipes", "/admin/packages"} {
			_, page, _ := b.get(path)
			if got := strings.Contains(page, "(DEV key, development only)"); got != on {
				t.Fatalf("devKey %v, %s: DEV label shown %v", on, path, got)
			}
		}
		if _, page, _ := b.get("/admin/"); strings.Contains(page, "DEV publisher key trusted") != on {
			t.Fatalf("devKey %v: overview warning wrong", on)
		}
	}
}

// The hello's diskReadMBps reaches the recipe fingerprint (match.minDiskReadMBps).
func TestFingerprintDiskReadMBps(t *testing.T) {
	if f := fingerprint(protocol.Device{OS: "macOS", RAMMB: 8192, DiskReadMBps: 2100}); f.DiskReadMBps != 2100 || f.RAMMB != 8192 {
		t.Fatalf("%+v", f)
	}
}
