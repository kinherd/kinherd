// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/probe"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/signing"
	"kinherd.dev/hub/server/internal/store"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("../estimate/testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// tainted adds what a buggy or hostile node might send: fields outside the schema and identifying strings.
func tainted(t *testing.T, raw []byte) []byte {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	m["hostname"] = "alices-laptop"
	m["user"] = "alice"
	dev := m["device"].(map[string]any)
	dev["serial"] = "PF3XK2LM9Q7Z"
	dev["board"] = "board aa:bb:cc:dd:ee:ff"
	m["os"].(map[string]any)["machineId"] = "3f9a0c1e2b4d4e8f9a0c1e2b4d4e8f9a"
	m["warnings"] = []any{"could not read /home/alice/.config/aigw/node.json: denied", "lan 192.168.1.23 seen", "uuid 123e4567-e89b-12d3-a456-426614174000"}
	m["compute"].(map[string]any)["tflite"].(map[string]any)["via"] = "dlopen /home/alice/lib/libtensorflow-lite.so"
	b, _ := json.Marshal(m)
	return b
}

// probeNode connects a fake node with a probe in its hello, under owner, and waits until the probe is stored.
func (e *env) probeNode(name string, owner int64, raw []byte, dev protocol.Device) string {
	e.t.Helper()
	tok := e.ownerKey(name, "node", owner)
	ctx, cancel := context.WithCancel(context.Background())
	e.t.Cleanup(cancel)
	o := fakenode.Options{HubURL: e.ts.URL, Token: tok, Name: name, Models: []protocol.Model{{ID: "stub-" + name, Version: "1", Task: "image-embedding",
		Backend: "xnnpack-cpu", State: "loaded"}}, Probe: raw, Device: dev}
	go func() { _ = fakenode.Run(ctx, o) }()
	for i := 0; i < 300; i++ {
		if _, err := e.st.ProbeOf(name); err == nil {
			return tok
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.t.Fatalf("probe of %s never stored", name)
	return ""
}

func TestProbeStoredSanitisedAndOwnerScoped(t *testing.T) {
	e := newEnv(t, nil)
	alice, bob := e.owner("alice"), e.owner("bob")
	nodeTok := e.probeNode("alice-laptop", alice, tainted(t, fixture(t, "x86-laptop-probe.json")), protocol.Device{})
	e.probeNode("bob-pi", bob, fixture(t, "rpi5-probe.json"), protocol.Device{})
	aliceKey, bobKey := e.ownerKey("alice-app", "client", alice), e.ownerKey("bob-app", "client", bob)

	r := e.do("GET", "/v1/nodes/alice-laptop/probe", adminKey, nil)
	if r.status != 200 {
		t.Fatalf("admin read: %d %s", r.status, r.body)
	}
	body := string(r.body)
	for _, bad := range []string{"alices-laptop", "hostname", `"user"`, "PF3XK2LM9Q7Z", "serial", "aa:bb:cc", "machineId", "3f9a0c1e", "/home", "alice/",
		"192.168", "123e4567"} {
		if strings.Contains(body, bad) {
			t.Errorf("stored probe still contains %q: %s", bad, body)
		}
	}
	var got struct {
		Probe probe.Probe `json:"probe"`
	}
	_ = json.Unmarshal(r.body, &got)
	if got.Probe.TakenAt != "2026-11-18T15:00Z" || got.Probe.Compute.TFLite.Via != "dlopen libtensorflow-lite.so" || got.Probe.CPU.Model == "" ||
		got.Probe.Bench == nil || len(got.Probe.Bench.Runtimes) != 1 {
		t.Errorf("sanitised probe lost real data: %+v", got.Probe)
	}
	if !strings.Contains(body, "could not read node.json denied") {
		t.Errorf("warnings keep their text, without the path: %s", body)
	}

	// Owner scoping: own owner's client key and the node's own key may read; another owner's keys may not (404).
	for _, c := range []struct {
		key  string
		path string
		want int
	}{
		{aliceKey, "/v1/nodes/alice-laptop/probe", 200},
		{nodeTok, "/v1/nodes/alice-laptop/probe", 200},
		{nodeTok, "/v1/nodes/alice-laptop/estimate", 200},
		{bobKey, "/v1/nodes/alice-laptop/probe", 404},
		{bobKey, "/v1/nodes/alice-laptop/estimate", 404},
		{aliceKey, "/v1/nodes/bob-pi/probe", 404},
		{nodeTok, "/v1/nodes/bob-pi/probe", 404},
		{bobKey, "/v1/nodes/bob-pi/estimate", 200},
		{bobKey, "/v1/admin/probes", 403},
		{"", "/v1/nodes/bob-pi/probe", 401},
	} {
		if r := e.do("GET", c.path, c.key, nil); r.status != c.want {
			t.Errorf("GET %s: %d, want %d: %s", c.path, r.status, c.want, r.body)
		}
	}
	r = e.do("GET", "/v1/admin/probes", adminKey, nil)
	if r.status != 200 || !strings.Contains(string(r.body), "alice-laptop") || !strings.Contains(string(r.body), "bob-pi") {
		t.Fatalf("admin list: %d %s", r.status, r.body)
	}

	// A revoked node's probe is deleted.
	k, err := e.st.ListKeys(false)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range k {
		if key.Name == "bob-pi" {
			if err := e.srv.revoke(key.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := e.st.ProbeOf("bob-pi"); err == nil {
		t.Fatal("probe survived the key's revocation")
	}
	var n int
	_ = e.st.DB().QueryRow(`SELECT COUNT(*) FROM node_probes WHERE node='bob-pi'`).Scan(&n)
	if n != 0 {
		t.Fatal("probe row survived the key's revocation")
	}
}

func TestBadProbeIgnored(t *testing.T) {
	e := newEnv(t, nil)
	big := bytes.Repeat([]byte("x"), probe.MaxBytes)
	raw, _ := json.Marshal(map[string]any{"probeVersion": 1, "os": map[string]any{"arch": "x86_64"}, "warnings": []string{string(big)}})
	v2 := []byte(`{"probeVersion": 2, "os": {"arch": "x86_64"}}`)
	for name, p := range map[string][]byte{"too-big": raw, "v2": v2} {
		tok := e.ownerKey(name, "node", store.HomeOwner)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			_ = fakenode.Run(ctx, fakenode.Options{HubURL: e.ts.URL, Token: tok, Name: name, Probe: p,
				Models: []protocol.Model{{ID: "m-" + name, Version: "1", Task: "image-embedding", State: "loaded"}}})
		}()
		for i := 0; i < 300 && !e.srv.Nodes().Has("m-"+name); i++ {
			time.Sleep(10 * time.Millisecond)
		}
		if !e.srv.Nodes().Has("m-" + name) {
			t.Fatalf("%s: a bad probe must not stop the node", name)
		}
	}
	time.Sleep(50 * time.Millisecond)
	if ps, _ := e.st.Probes(time.Time{}); len(ps) != 0 {
		t.Fatalf("bad probes were stored: %+v", ps)
	}
}

// Only a market without a price table suggests prices from a device's speed. Any other hub names none, neither in the
// estimates nor on the node's page.
func TestEstimateNamesAPriceOnlyInTheMarketplace(t *testing.T) {
	for _, c := range []struct {
		name string
		mut  func(*config.Config)
		want bool
	}{
		{"plain hub", nil, false},
		{"market without a price table", func(c *config.Config) { c.Market.Enabled = true }, true},
		{"credits", func(c *config.Config) { c.Market.Enabled, c.Market.PriceTable = true, true }, false},
	} {
		e := newEnv(t, c.mut)
		e.probeNode("pi", store.HomeOwner, fixture(t, "rpi5-probe.json"), protocol.Device{Manufacturer: "Raspberry Pi", Model: "Raspberry Pi 5 Model B Rev 1.0",
			RAMMB: 8048, Accelerators: []string{"cpu"}})
		node := e.do("GET", "/v1/nodes/pi/estimate", adminKey, nil)
		public := e.do("POST", "/public/v1/estimate", "", fixture(t, "x86-laptop-probe.json"))
		_, page, _ := login(t, e).get("/admin/nodes/pi")
		for what, r := range map[string]resp{"node": node, "public": public} {
			if r.status != 200 || strings.Contains(string(r.body), `"price"`) != c.want {
				t.Errorf("%s, %s estimate: %d, price %v", c.name, what, r.status, !c.want)
			}
		}
		if strings.Contains(page, "Suggested price") != c.want || !strings.Contains(page, "What it can run") {
			t.Errorf("%s: node page, price %v", c.name, !c.want)
		}
	}
}

func TestNodeEstimateHTTP(t *testing.T) {
	e := newMarketEnv(t, nil)
	e.probeNode("pi", store.HomeOwner, fixture(t, "rpi5-probe.json"), protocol.Device{Manufacturer: "Raspberry Pi", Model: "Raspberry Pi 5 Model B Rev 1.0",
		RAMMB: 8048, Accelerators: []string{"cpu"}})
	r := e.do("GET", "/v1/nodes/pi/estimate", adminKey, nil)
	if r.status != 200 {
		t.Fatalf("%d %s", r.status, r.body)
	}
	var out struct {
		Estimate struct {
			Basis     string
			Estimates []struct {
				Model, Verdict, Source, Confidence string
				Installed                          bool
				P50MS                              *float64
				Price                              *struct {
					Price         float64
					LatencySource string
					Class         string
				}
			}
		}
	}
	if err := json.Unmarshal(r.body, &out); err != nil {
		t.Fatal(err)
	}
	if out.Estimate.Basis != "probe+hello" {
		t.Errorf("basis %q", out.Estimate.Basis)
	}
	seen := map[string]bool{}
	for _, x := range out.Estimate.Estimates {
		seen[x.Model] = true
		switch x.Model {
		case "clip-l14-336":
			if x.Verdict != "runs-slowly" {
				t.Errorf("CLIP L/14 on the Pi: %s", x.Verdict)
			}
		case "efficientnet-lite4-int8":
			if x.Verdict != "runs" || x.Price == nil || x.Price.Price <= 0 || x.Price.Class != "cpu" || x.Price.LatencySource != "estimate" {
				t.Errorf("lite4 on the Pi: %+v %+v", x, x.Price)
			}
		case "stub-pi":
			if !x.Installed {
				t.Errorf("the node's own model is in the table, installed: %+v", x)
			}
		}
	}
	for _, id := range []string{"clip-l14-336", "efficientnet-lite4-int8", "mobilenet-v2-int8", "stub-pi"} {
		if !seen[id] {
			t.Errorf("no estimate for %s", id)
		}
	}
	// Benchmarks the node sends win over the probe.
	if _, err := e.st.AddResult(store.Result{Model: "efficientnet-lite4-int8", Version: "1.0.0", Device: store.Device{Manufacturer: "Raspberry Pi",
		Model: "Raspberry Pi 5 Model B Rev 1.0"}, Backend: "xnnpack-cpu", Status: "works", P50MS: ptrF(80), Source: "auto", SubmittedBy: "pi"}); err != nil {
		t.Fatal(err)
	}
	r = e.do("GET", "/v1/nodes/pi/estimate", adminKey, nil)
	if !strings.Contains(string(r.body), `"source":"benchmark"`) || !strings.Contains(string(r.body), `"source":"probe+calibrated"`) {
		t.Fatalf("benchmark + calibration expected: %s", r.body)
	}
	if r := e.do("GET", "/v1/nodes/nope/estimate", adminKey, nil); r.status != 404 {
		t.Fatalf("unknown node: %d", r.status)
	}
}

func ptrF(v float64) *float64 { return &v }

// A signed manifest's compute object is validated by the package store and wins over the seeded catalogue.
func TestManifestComputeInCatalogue(t *testing.T) {
	priv, trust := publisher(t)
	e := newEnv(t, trust)
	signed := func(id string, comp any) map[string][]byte {
		model := bytes.Repeat([]byte("0123456789"), 500)
		sum := sha256.Sum256(model)
		m := map[string]any{"schema": 1, "id": id, "version": "2", "task": "image-embedding", "file": "model.tflite",
			"sha256": hex.EncodeToString(sum[:]), "runtime": "litert", "accelerators": []any{"cpu"}, "memoryMB": 25,
			"input":  map[string]any{"kind": "image", "size": 224, "preprocess": "center-crop", "layout": "NHWC", "dtype": "uint8"},
			"output": map[string]any{"kind": "embedding", "dim": 768}, "compute": comp}
		doc, _ := signing.Normalize(m)
		_, _ = signing.Sign(doc.(map[string]any), priv)
		b, _ := json.Marshal(doc)
		return map[string][]byte{"manifest.json": b, "model.tflite": model}
	}
	bad := signed("bad-compute", map[string]any{"quant": "fp8", "gflopsPerInvoke": -1})
	if r := e.do("POST", "/v1/admin/packages", adminKey, tarBytes(bad), "Content-Type", "application/x-tar"); r.status != 400 ||
		!strings.Contains(string(r.body), "compute.quant") {
		t.Fatalf("invalid compute accepted: %d %s", r.status, r.body)
	}
	good := signed("mobilenet-v2-int8", map[string]any{"gflopsPerInvoke": 60, "invokesPerRequest": 1, "weightDtype": "int8", "quant": "int8",
		"ops": []any{"CONV_2D"}})
	if r := e.do("POST", "/v1/admin/packages", adminKey, tarBytes(good), "Content-Type", "application/x-tar"); r.status != 201 {
		t.Fatalf("upload: %d %s", r.status, r.body)
	}
	for _, m := range e.srv.catalogue(nil, store.HomeOwner) {
		if m.ID == "mobilenet-v2-int8" && (m.Compute == nil || m.Compute.GflopsPerInvoke != 60 || m.Version != "2" || m.MemoryMB != 25) {
			t.Fatalf("manifest compute must win: %+v %+v", m, m.Compute)
		}
	}
}

func TestDashboardNodePage(t *testing.T) {
	e := newEnv(t, nil)
	e.probeNode("pi", store.HomeOwner, fixture(t, "rpi5-probe.json"), protocol.Device{Manufacturer: "Raspberry Pi", Model: "Raspberry Pi 5 Model B Rev 1.0"})
	e.node("tv", fakenode.Options{Name: "TV", Device: protocol.Device{Manufacturer: "TCL", Model: "Smart TV Pro", RAMMB: 2458, Accelerators: []string{"npu", "cpu"}}})
	b := login(t, e)
	st, page, _ := b.get("/admin/nodes")
	if st != 200 || !strings.Contains(page, `href="/admin/nodes/pi"`) {
		t.Fatalf("nodes page %d", st)
	}
	st, page, _ = b.get("/admin/nodes/pi")
	for _, want := range []string{"Cortex-A76", "7310 MB available", "xnnpack-cpu", "clip-l14-336", "runs-slowly", "efficientnet-lite4-int8", "Basis: probe"} {
		if st != 200 || !strings.Contains(page, want) {
			t.Fatalf("node page %d lacks %q:\n%s", st, want, page)
		}
	}
	st, page, _ = b.get("/admin/nodes/tv")
	if st != 200 || !strings.Contains(page, "No probe stored") || !strings.Contains(page, "registry") {
		t.Fatalf("probe-less node page %d:\n%s", st, page)
	}
	if st, _, _ := b.get("/admin/nodes/nope"); st != 404 {
		t.Fatalf("unknown node: %d", st)
	}
}

func TestPostEstimate(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.Public.EstimatePerMinute = 4 })
	r := e.do("POST", "/v1/estimate", "", fixture(t, "x86-laptop-probe.json"), "Content-Type", "application/json")
	if r.status != 200 {
		t.Fatalf("%d %s", r.status, r.body)
	}
	if !strings.Contains(string(r.body), `"model":"efficientnet-lite4-int8","version":"1.0.0","task":"image-classification","verdict":"runs"`) {
		t.Fatalf("lite4 should run on the laptop: %s", r.body)
	}
	// Hello facts only (an Android phone today): low confidence, the registry's benchmark of that device.
	body, _ := json.Marshal(map[string]any{"device": map[string]any{"manufacturer": "Google", "model": "Pixel 7 Pro", "ramMB": 12288,
		"accelerators": []string{"gpu", "npu", "cpu"}}})
	r = e.do("POST", "/public/v1/estimate", "", body)
	if r.status != 200 || !strings.Contains(string(r.body), `"basis":"hello","confidence":"low"`) || !strings.Contains(string(r.body), `"source":"registry"`) {
		t.Fatalf("hello-only: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/v1/estimate", "", []byte(`{"probeVersion": 7}`)); r.status != 400 {
		t.Fatalf("wrong version: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/v1/estimate", "", bytes.Repeat([]byte(" "), 80<<10)); r.status != 429 && r.status != 413 {
		t.Fatalf("oversized: %d", r.status)
	}
	if r := e.do("POST", "/v1/estimate", "", fixture(t, "rpi5-probe.json")); r.status != 429 {
		t.Fatalf("5th call in a minute: %d (limit 4)", r.status)
	}
	if ps, _ := e.st.Probes(time.Time{}); len(ps) != 0 {
		t.Fatal("POST /v1/estimate must not store anything")
	}
	if r := e.do("GET", "/v1/estimate", "", nil); r.status != 405 && r.status != 429 {
		t.Fatalf("GET: %d", r.status)
	}
}

func TestProbeAggregateKAnonymity(t *testing.T) {
	e := newEnv(t, nil)
	alice, bob := e.owner("alice"), e.owner("bob")
	put := func(name string, owner int64, raw []byte) {
		t.Helper()
		_ = e.ownerKey(name, "node", owner)
		k, _ := e.st.ListKeys(false)
		var id int64
		for _, x := range k {
			if x.Name == name {
				id = x.ID
			}
		}
		p, err := probe.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := e.st.PutProbe(name, id, p.JSON(), p.Class().Key(), p.Excluded(), time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	pi, laptop, docker := fixture(t, "rpi5-probe.json"), fixture(t, "x86-laptop-probe.json"), fixture(t, "sample-probe-docker-arm64.json")
	put("pi-1", alice, pi)
	put("pi-2", alice, pi)
	put("lap-1", alice, laptop)
	put("lap-2", bob, laptop)
	for i := 0; i < 4; i++ { // containers never count
		put(fmt.Sprintf("dock-%d", i), []int64{alice, bob}[i%2], docker)
	}
	get := func() string {
		r := e.do("GET", "/public/v1/registry/probes", "", nil)
		if r.status != 200 {
			t.Fatalf("%d %s", r.status, r.body)
		}
		return string(r.body)
	}
	if b := get(); strings.Contains(b, "Raspberry") || strings.Contains(b, "ThinkPad") || strings.Contains(b, "Apple") {
		t.Fatalf("below k=3 (or containers) nothing is published: %s", b)
	}
	put("pi-3", alice, pi) // 3 Pis, one owner: still withheld (probeMinOwners 2)
	if b := get(); strings.Contains(b, "Raspberry") {
		t.Fatalf("one owner's three nodes must not be published: %s", b)
	}
	put("pi-4", bob, pi)
	r := e.do("GET", "/v1/registry/probes", adminKey, nil)
	var agg struct {
		Buckets []probeBucket
	}
	_ = json.Unmarshal(r.body, &agg)
	if len(agg.Buckets) != 1 || agg.Buckets[0].Nodes != 4 || agg.Buckets[0].Class.Product != "Raspberry Pi 5 Model B Rev 1.0" ||
		len(agg.Buckets[0].Backends) != 1 || agg.Buckets[0].Backends[0].RefModelP50Ms != 9.8 || agg.Buckets[0].MemoryTotalMB != 8048 {
		t.Fatalf("Pi bucket: %s", r.body)
	}
	for _, bad := range []string{"pi-1", "alice", "owner\"", "receivedAt", "takenAt"} {
		if strings.Contains(string(r.body), bad) {
			t.Errorf("aggregate leaks %q: %s", bad, r.body)
		}
	}
}
