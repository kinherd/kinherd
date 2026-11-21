// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/benchreg"
	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/nodes"
	"kinherd.dev/hub/server/internal/probe"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

// ownerNode creates an owner and a node key of it; established ages them past the registry trust thresholds
// (account ≥ 14 days, key ≥ 7 days). It returns the owner id, the node key's secret and id.
func ownerNode(t *testing.T, e *env, owner, node string, established bool) (int64, string, int64) {
	t.Helper()
	o, err := e.st.CreateOwner(owner)
	if err != nil {
		t.Fatal(err)
	}
	k, secret, err := e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: node, Kind: store.KindNode, Owner: o.ID})
	if err != nil {
		t.Fatal(err)
	}
	if established {
		now := time.Now()
		_, _ = e.st.DB().Exec(`UPDATE owners SET created_at=? WHERE id=?`, now.AddDate(0, 0, -15).UnixMilli(), o.ID)
		_, _ = e.st.DB().Exec(`UPDATE keys SET created_at=? WHERE id=?`, now.AddDate(0, 0, -8).UnixMilli(), k.ID)
		if _, err := e.st.SetRegistryTrusted(o.ID, true, "admin", "test"); err != nil {
			t.Fatal(err)
		}
		e.srv.regCache.invalidate()
	}
	return o.ID, secret, k.ID
}

const acme = `{"manufacturer":"Acme","model":"Board X1","soc":"AX1","os":"Linux 6.1"}`

func submit(t *testing.T, e *env, key, body string) {
	t.Helper()
	if r := e.do("POST", "/v1/registry/results", key, []byte(body)); r.status != 201 {
		t.Fatalf("submit: %d %s", r.status, r.body)
	}
	e.srv.regCache.invalidate() // as if the 60 s TTL had run out (submissions do not invalidate)
}

func result(model, device, backend string, p50 float64, notes string) string {
	return fmt.Sprintf(`{"model":%q,"version":"1.0","device":%s,"backend":%q,"status":"works","p50ms":%v,"p95ms":%v,"notes":%q,"tweaks":%q}`,
		model, device, backend, p50, p50*2, notes, notes)
}

// Secrets that must never reach a public page.
var privateBits = []string{"bob-node-xyz", "carol-secret-node", "dave-node", "mallory", "10.0.0.42", "private note", "submittedBy", `"owner":`,
	"keyId", "probe", "Bob", "Carol", "withheld", "waiting"}

var exactTime = regexp.MustCompile(`\d{2}:\d{2}|\d{4}-\d{2}-\d{2}T|\b1\d{12}\b`)

func assertNoLeak(t *testing.T, where string, body []byte) {
	t.Helper()
	for _, s := range privateBits {
		if strings.Contains(string(body), s) {
			t.Errorf("%s leaks %q", where, s)
		}
	}
	if m := exactTime.Find(body); m != nil {
		t.Errorf("%s has an exact time %q", where, m)
	}
}

func k3(c *config.Config) { c.Public.RegistryMinOwners = 3 }

type cellJSON struct {
	Model, Backend, Verdict, Week, Month, Owners string
	Detailed                                     bool
	Works                                        *int     `json:"works"`
	P50MS                                        *float64 `json:"p50ms"`
	P95MS                                        *float64 `json:"p95ms"`
	P50Range                                     string   `json:"p50Range"`
	Versions                                     []string `json:"versions"`
	TweakNotes                                   []string `json:"tweakNotes"`
}

func deviceCells(t *testing.T, e *env, slug string) (int, []cellJSON) {
	t.Helper()
	r := e.do("GET", "/public/v1/registry/devices/"+slug, "", nil)
	var dev struct {
		Cells []cellJSON `json:"cells"`
	}
	_ = json.Unmarshal(r.body, &dev)
	return r.status, dev.Cells
}

func TestPublicRegistryKAnonymous(t *testing.T) {
	e := newEnv(t, k3)
	_, bob, _ := ownerNode(t, e, "Bob", "bob-node-xyz", true)
	_, carol, _ := ownerNode(t, e, "Carol", "carol-secret-node", true)
	_, dave, _ := ownerNode(t, e, "Dave", "dave-node", true)
	const slug = "acme-board-x1-ax1"
	// The operator (twice: still one owner) and Bob: two owners, nothing public.
	submit(t, e, adminKey, result("tiny-det", acme, "CPU", 40, "operator curated tweak"))
	submit(t, e, adminKey, result("tiny-det", acme, "cpu", 42, "operator curated tweak"))
	submit(t, e, bob, result("tiny-det", acme, "cpu", 50, "private note from bob-node-xyz at 10.0.0.42"))
	submit(t, e, dave, result("other-model", `{"manufacturer":"Zeta","model":"Phone Z"}`, "cpu", 5, "dave-node private note"))
	// Five fresh accounts (a Sybil burst) do not count.
	for i := 0; i < 5; i++ {
		_, m, _ := ownerNode(t, e, fmt.Sprint("mallory", i), fmt.Sprint("mallory-node", i), false)
		submit(t, e, m, result("tiny-det", acme, "cpu", 1, ""))
	}
	for _, p := range []string{"/public/registry/devices/" + slug, "/public/v1/registry/devices/" + slug, "/public/registry/models/tiny-det",
		"/public/v1/registry/models/tiny-det"} {
		if r := e.do("GET", p, "", nil); r.status != 404 {
			t.Fatalf("%s public with 2 trusted owners: %d %s", p, r.status, r.body)
		}
	}
	idx := e.do("GET", "/public/v1/registry/index", "", nil).json(t)
	if _, ok := idx["withheld"]; ok || len(idx["cells"].([]any)) != 0 || idx["minOwners"].(float64) != 3 {
		t.Fatalf("index %v", idx)
	}
	// Carol makes three trusted owners: public, but coarse (fewer than 2k).
	submit(t, e, carol, result("tiny-det", acme, "cpu", 60, "private note"))
	st, cells := deviceCells(t, e, slug)
	if st != 200 || len(cells) != 1 {
		t.Fatalf("3 owners: %d %+v", st, cells)
	}
	c := cells[0]
	if c.Detailed || c.P50MS != nil || c.P95MS != nil || c.Works != nil || c.Versions != nil || c.P50Range != "30-100 ms" || c.Owners != "3-9" ||
		len(c.TweakNotes) != 1 || c.TweakNotes[0] != "operator curated tweak" || c.Backend != "cpu" {
		t.Fatalf("coarse cell %+v", c)
	}
	if c.Week != "" || !regexp.MustCompile(`^\d{4}-\d{2}$`).MatchString(c.Month) { // coarse: the month only
		t.Fatalf("week %q month %q", c.Week, c.Month)
	}
	// Every public page and JSON: no private data, no exact times, no scripts, strict CSP, caching.
	for _, p := range []string{"/public/registry", "/public/registry?q=acme", "/public/registry/devices/" + slug, "/public/registry/models/tiny-det",
		"/public/v1/registry/index", "/public/v1/registry/devices/" + slug, "/public/v1/registry/models/tiny-det", "/public/v1/registry",
		"/public/v1/registry/devices"} {
		r := e.do("GET", p, "", nil)
		if r.status != 200 {
			t.Fatalf("%s: %d", p, r.status)
		}
		if p != "/public/v1/registry" { // the legacy list keeps its day-precision dates and curated notes
			assertNoLeak(t, p, r.body)
		}
		if strings.Contains(string(r.body), "bob-node") || strings.Contains(string(r.body), "10.0.0.42") || strings.Contains(string(r.body), "Zeta") {
			t.Errorf("%s leaks a single owner's submission", p)
		}
		if p != "/public/v1/registry" && (strings.Contains(string(r.body), "46") || strings.Contains(string(r.body), `"1.0"`)) {
			t.Errorf("%s has exact figures of a coarse cell", p)
		}
		if r.header.Get("ETag") == "" || r.header.Get("Cache-Control") != "public, max-age=300" {
			t.Errorf("%s caching headers %v", p, r.header)
		}
		if nm := e.do("GET", p, "", nil, "If-None-Match", r.header.Get("ETag")); nm.status != 304 {
			t.Errorf("%s: If-None-Match → %d", p, nm.status)
		}
		if strings.HasPrefix(p, "/public/registry") {
			csp := r.header.Get("Content-Security-Policy")
			if !strings.Contains(csp, "default-src 'none'") || strings.Contains(csp, "script-src") || strings.Contains(strings.ToLower(string(r.body)), "<script") ||
				!strings.HasPrefix(r.header.Get("Content-Type"), "text/html") {
				t.Errorf("%s: csp %q", p, csp)
			}
		}
	}
	page := string(e.do("GET", "/public/registry", "", nil).body)
	if !strings.Contains(page, `href="/public/registry/devices/`+slug+`"`) || !strings.Contains(page, "tiny-det") {
		t.Fatalf("index page:\n%s", page)
	}
	if r := e.do("GET", "/public/registry?q=nothing-like-this", "", nil); strings.Contains(string(r.body), slug) {
		t.Fatal("search did not filter")
	}
	if r := e.do("GET", "/public/registry/devices/"+slug, "", nil); !strings.Contains(string(r.body), "30-100 ms") || !strings.Contains(string(r.body), "3-9 owners") {
		t.Fatalf("device page:\n%s", r.body)
	}
	// Three more established owners: 6 = 2k, exact figures (median across owners of each owner's median).
	for i, p50 := range []float64{70, 80, 90} {
		_, sec, _ := ownerNode(t, e, fmt.Sprint("Owner", i), fmt.Sprint("owner-node", i), true)
		submit(t, e, sec, result("tiny-det", acme, "cpu", p50, ""))
	}
	_, cells = deviceCells(t, e, slug)
	c = cells[0]
	if !c.Detailed || c.P50MS == nil || c.Works == nil || *c.Works != 6 || len(c.Versions) != 1 || c.P50Range != "" || c.Owners != "3-9" {
		t.Fatalf("detailed cell %+v", c)
	}
	if *c.P50MS != 65 { // owners 42, 50, 60, 70, 80, 90 → 65
		t.Fatalf("p50 %v", *c.P50MS)
	}
	if r := e.do("GET", "/public/registry/devices/"+slug, "", nil); !strings.Contains(string(r.body), "65 ms") {
		t.Fatalf("device page:\n%s", r.body)
	}
	if r := e.do("GET", "/public/registry/registry.css", "", nil); r.status != 200 || !strings.HasPrefix(r.header.Get("Content-Type"), "text/css") {
		t.Fatalf("css %d", r.status)
	}
	if r := e.do("POST", "/public/registry", "", []byte("x")); r.status != 405 {
		t.Fatalf("POST page: %d", r.status)
	}
	// The legacy per-result list shows the operator's results only.
	legacy := e.do("GET", "/public/v1/registry?model=tiny-det", "", nil).json(t)
	if legacy["count"].(float64) != 2 {
		t.Fatalf("legacy list %v", legacy)
	}
}

func TestPublicDevicesProvenance(t *testing.T) {
	e := newEnv(t, nil)
	_, bob, _ := ownerNode(t, e, "Bob", "bob-node-xyz", true)
	submit(t, e, adminKey, `{"model":"m","device":{"manufacturer":"Acme","model":"Board X1","name":"Acme X1 (curated)","notes":"op"},"status":"works"}`)
	submit(t, e, bob, `{"model":"m","device":{"manufacturer":"Acme","model":"Board X1","name":"Bob's board","notes":"10.0.0.42"},"status":"works"}`)
	submit(t, e, bob, `{"model":"m","device":{"manufacturer":"Zeta","model":"Phone Z","name":"Bob's phone"},"status":"works"}`)
	r := e.do("GET", "/public/v1/registry/devices", "", nil)
	body := string(r.body)
	if strings.Contains(body, "Zeta") || strings.Contains(body, "Bob") || strings.Contains(body, "10.0.0.42") || strings.Contains(body, `"os"`) ||
		strings.Contains(body, "ramMB") || strings.Contains(body, "notes") || !strings.Contains(body, `"slug":"acme-board-x1"`) {
		t.Fatalf("public devices: %s", body)
	}
	all := string(e.do("GET", "/v1/registry/devices", adminKey, nil).body)
	if !strings.Contains(all, "Acme X1 (curated)") || strings.Contains(all, "Bob's") {
		t.Fatalf("a node overwrote a device name: %s", all)
	}
}

func TestRegistryProbeFingerprintWins(t *testing.T) {
	e := newEnv(t, nil)
	_, bob, keyID := ownerNode(t, e, "Bob", "bob-pi", true)
	p, err := probe.Parse(fixture(t, "rpi5-probe.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.PutProbe("bob-pi", keyID, p.JSON(), p.Class().Key(), p.Excluded(), time.Now()); err != nil {
		t.Fatal(err)
	}
	submit(t, e, bob, result("fp-m", `{"manufacturer":"Google","model":"Pixel 9 Pro","soc":"Tensor G4"}`, "cpu", 10, ""))
	n := &nodes.Node{Name: "bob-pi", KeyID: keyID, Device: protocol.Device{Manufacturer: "Apple", Model: "Mac Studio"}}
	p50 := 5.0
	e.srv.ingestBenchmark(n, protocol.Benchmark{Results: []protocol.BenchResult{{Model: "fp-m2", Version: "1", Backend: "cpu", Status: "works", P50MS: &p50}}})
	rs, _ := e.st.Results(store.Filter{Model: "fp-m*"})
	if len(rs) != 2 {
		t.Fatalf("%d results", len(rs))
	}
	for _, r := range rs {
		if r.Device.Manufacturer != "Raspberry Pi" || r.Device.SoC != "brcm,bcm2712" || !strings.HasPrefix(r.Device.Model, "Raspberry Pi 5") {
			t.Fatalf("claimed device kept: %+v", r.Device)
		}
	}
}

func TestBenchmarkFrameOwner(t *testing.T) {
	e := newEnv(t, nil)
	owner, _, keyID := ownerNode(t, e, "Erin", "erin-pi", false)
	n := &nodes.Node{Name: "erin-pi", KeyID: keyID, Device: protocol.Device{Manufacturer: "Raspberry Pi", Model: "5", RAMMB: 8192}}
	p := 12.5
	e.srv.ingestBenchmark(n, protocol.Benchmark{Results: []protocol.BenchResult{{Model: "m", Version: "1", Backend: "cpu", Status: "works", P50MS: &p}}})
	e.srv.ingestBenchmark(n, protocol.Benchmark{Results: []protocol.BenchResult{{Model: "m", Version: "1", Backend: "cpu", Status: "works", P50MS: &p}}})
	rs, _ := e.st.Results(store.Filter{Model: "m"})
	if len(rs) != 1 || rs[0].Owner != owner || rs[0].Via != store.ViaFrame || rs[0].SubmittedBy != "erin-pi" || rs[0].KeyID != keyID || rs[0].Trusted {
		t.Fatalf("frame results %+v", rs)
	}
	// A frame of a key that no longer exists is dropped, not filed as the operator's.
	gone := &nodes.Node{Name: "ghost", KeyID: 999999, Device: protocol.Device{Manufacturer: "X", Model: "Y"}}
	e.srv.ingestBenchmark(gone, protocol.Benchmark{Results: []protocol.BenchResult{{Model: "m", Version: "1", Backend: "cpu", Status: "works", P50MS: &p}}})
	if rs, _ := e.st.Results(store.Filter{Model: "m"}); len(rs) != 1 {
		t.Fatalf("ghost filed: %+v", rs)
	}
}

func TestRegistryCache(t *testing.T) {
	e := newEnv(t, k3)
	builds := func() int64 { return e.srv.regCache.n.Load() }
	e.do("GET", "/public/v1/registry/index", "", nil)
	b0 := builds()
	for i := 0; i < 5; i++ {
		e.do("GET", "/public/registry", "", nil)
		e.do("GET", "/public/v1/registry/index", "", nil)
	}
	if builds() != b0 {
		t.Fatalf("rebuilt on every request: %d → %d", b0, builds())
	}
	// A submission does not rebuild (the TTL does); moderation does at once.
	if r := e.do("POST", "/v1/registry/results", adminKey, []byte(result("m", acme, "cpu", 10, ""))); r.status != 201 {
		t.Fatal(r.status)
	}
	e.do("GET", "/public/v1/registry/index", "", nil)
	if builds() != b0 {
		t.Fatalf("a submission rebuilt the registry: %d", builds())
	}
	rs, _ := e.st.Results(store.Filter{Model: "m"})
	b := login(t, e)
	_, page, _ := b.get("/admin/registry")
	b.post(fmt.Sprintf("/admin/registry/results/%d/hide", rs[0].ID), url.Values{"csrf": {csrfOf(t, page)}})
	e.do("GET", "/public/v1/registry/index", "", nil)
	if builds() != b0+1 {
		t.Fatalf("moderation did not rebuild: %d → %d", b0, builds())
	}
}

// While an expired registry is rebuilt, readers get the previous one at once; after an invalidation they wait.
func TestRegistryCacheServesStale(t *testing.T) {
	var c registryCache
	mk := func(k int) func() (benchreg.Registry, error) {
		return func() (benchreg.Registry, error) { return benchreg.Registry{K: k}, nil }
	}
	if r, _ := c.get(mk(1)); r.K != 1 {
		t.Fatal(r.K)
	}
	c.at = time.Now().Add(-2 * registryTTL) // expired
	release, started := make(chan struct{}), make(chan struct{})
	go func() {
		_, _ = c.get(func() (benchreg.Registry, error) { close(started); <-release; return benchreg.Registry{K: 2}, nil })
	}()
	<-started
	done := make(chan int)
	go func() { r, _ := c.get(mk(3)); done <- r.K }()
	select {
	case k := <-done:
		if k != 1 {
			t.Fatalf("got %d, want the previous build", k)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reader queued behind the build")
	}
	close(release)
	for i := 0; i < 100; i++ {
		if r, _ := c.get(mk(4)); r.K == 2 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("rebuilt registry never served")
}

func TestRegistryTrustToggle(t *testing.T) {
	e := newEnv(t, k3)
	_, bob, _ := ownerNode(t, e, "Bob", "bob-node-xyz", true)
	_, carol, _ := ownerNode(t, e, "Carol", "carol-secret-node", true)
	zedID, zed, _ := ownerNode(t, e, "Zed", "zed-node", true)
	if _, err := e.st.SetRegistryTrusted(zedID, false, "admin", ""); err != nil { // aged, but not vouched for
		t.Fatal(err)
	}
	submit(t, e, bob, result("tiny-det", acme, "cpu", 42, ""))
	submit(t, e, carol, result("tiny-det", acme, "cpu", 44, ""))
	submit(t, e, zed, result("tiny-det", acme, "cpu", 46, ""))
	pub := func() int { return e.do("GET", "/public/v1/registry/devices/acme-board-x1-ax1", "", nil).status }
	if pub() != 404 {
		t.Fatal("public with an unflagged owner counted")
	}
	b := login(t, e)
	_, page, _ := b.get("/admin/registry")
	if !strings.Contains(page, "Registry-trusted owners") || !strings.Contains(page, fmt.Sprintf("/admin/registry/owners/%d/trust", zedID)) {
		t.Fatalf("toggle missing:\n%s", page)
	}
	tok := csrfOf(t, page)
	if st, _, _ := b.post(fmt.Sprintf("/admin/registry/owners/%d/trust", zedID), url.Values{"csrf": {tok}, "reason": {"met in person"}}); st != 303 {
		t.Fatalf("trust: %d", st)
	}
	if pub() != 200 { // Zed's earlier result counts now
		t.Fatal("not public after trusting")
	}
	if st, _, _ := b.post(fmt.Sprintf("/admin/registry/owners/%d/untrust", zedID), url.Values{"csrf": {tok}}); st != 303 || pub() != 404 {
		t.Fatalf("untrust: %d", st)
	}
	if st, _, _ := b.post("/admin/registry/owners/1/trust", url.Values{"csrf": {tok}}); st != 404 {
		t.Fatalf("operator toggle: %d", st)
	}
	evs, _ := e.st.AccountEvents(zedID, 10)
	got := []string{}
	for _, ev := range evs {
		got = append(got, ev.Event)
	}
	if len(got) < 2 || !strings.Contains(strings.Join(got, ","), "registry-trust") || !strings.Contains(strings.Join(got, ","), "registry-untrust") {
		t.Fatalf("account events %v", got)
	}
	e.st.Flush()
	entries, _, _ := e.st.AuditPage(100, 0, "admin", "")
	n := 0
	for _, x := range entries {
		if x.Method == "MODERATE" && strings.Contains(x.Endpoint, "trust-owner") {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("audited trust changes: %d", n)
	}
}

func TestRegistryModerationDashboard(t *testing.T) {
	e := newEnv(t, k3)
	_, bob, _ := ownerNode(t, e, "Bob", "bob-node-xyz", true)
	carolID, carol, _ := ownerNode(t, e, "Carol", "carol-secret-node", true)
	_, dave, _ := ownerNode(t, e, "Dave", "dave-node", true)
	submit(t, e, adminKey, result("tiny-det", acme, "cpu", 40, ""))
	submit(t, e, bob, result("tiny-det", acme, "cpu", 42, ""))
	submit(t, e, carol, result("tiny-det", acme, "cpu", 44, ""))
	submit(t, e, dave, result("tiny-det", acme, "cpu", 900, "")) // an outlier
	pub := func() int { return e.do("GET", "/public/v1/registry/devices/acme-board-x1-ax1", "", nil).status }
	if pub() != 200 {
		t.Fatal("not public with 4 owners")
	}
	b := login(t, e)
	st, page, _ := b.get("/admin/registry?model=tiny-det")
	if st != 200 || !strings.Contains(page, "outlier") || !strings.Contains(page, "dave-node") || !strings.Contains(page, "1 device class × model") {
		t.Fatalf("admin page %d:\n%s", st, page)
	}
	tok := csrfOf(t, page)
	rs, _ := e.st.Results(store.Filter{Model: "tiny-det"})
	var daveID, carolRes int64
	for _, r := range rs {
		switch r.SubmittedBy {
		case "dave-node":
			daveID = r.ID
		case "carol-secret-node":
			carolRes = r.ID
		}
	}
	// Hide the outlier: still 3 owners, still public; exclude Carol's node: withheld.
	if st, _, _ := b.post(fmt.Sprintf("/admin/registry/results/%d/hide", daveID), url.Values{"csrf": {tok}, "reason": {"900 ms is bogus"}}); st != 303 {
		t.Fatalf("hide: %d", st)
	}
	if pub() != 200 {
		t.Fatal("3 owners after hiding the outlier")
	}
	if st, _, _ := b.post("/admin/registry/nodes/exclude", url.Values{"csrf": {tok}, "node": {"carol-secret-node"}, "owner": {fmt.Sprint(carolID)}}); st != 303 {
		t.Fatalf("exclude: %d", st)
	}
	if pub() != 404 {
		t.Fatal("public after excluding a node (2 owners left)")
	}
	if st, _, _ := b.post(fmt.Sprintf("/admin/registry/results/%d/unhide", daveID), url.Values{"csrf": {tok}}); st != 303 || pub() != 200 {
		t.Fatalf("unhide: %d", st)
	}
	if st, _, _ := b.post(fmt.Sprintf("/admin/registry/results/%d/hide", carolRes), url.Values{}); st != 403 {
		t.Fatalf("hide without csrf: %d", st)
	}
	if st, _, _ := b.post("/admin/registry/results/999999/hide", url.Values{"csrf": {tok}}); st != 404 {
		t.Fatalf("unknown result: %d", st)
	}
	_, page, _ = b.get("/admin/registry")
	if !strings.Contains(page, "900 ms is bogus") || !strings.Contains(page, "exclude-node") || !strings.Contains(page, "Include again") {
		t.Fatalf("moderation log missing:\n%s", page)
	}
	e.st.Flush()
	entries, _, _ := e.st.AuditPage(100, 0, "admin", "")
	n := 0
	for _, x := range entries {
		if x.Method == "MODERATE" {
			n++
		}
	}
	if n != 3 {
		t.Fatalf("audited moderation actions: %d", n)
	}
}

func TestRegistryDefaultK(t *testing.T) {
	e := newEnv(t, nil)
	if e.srv.registryK() != 5 {
		t.Fatalf("default k %d", e.srv.registryK())
	}
	submit(t, e, adminKey, result("m", acme, "cpu", 10, ""))
	for i := 0; i < 3; i++ {
		_, sec, _ := ownerNode(t, e, fmt.Sprint("O", i), fmt.Sprint("o-node", i), true)
		submit(t, e, sec, result("m", acme, "cpu", 10, ""))
	}
	if st, _ := deviceCells(t, e, "acme-board-x1-ax1"); st != 404 {
		t.Fatal("public with 4 owners at k=5")
	}
	_, sec, _ := ownerNode(t, e, "O9", "o-node9", true)
	submit(t, e, sec, result("m", acme, "cpu", 10, ""))
	if st, cells := deviceCells(t, e, "acme-board-x1-ax1"); st != 200 || cells[0].Owners != "5-9" || cells[0].Detailed {
		t.Fatalf("k=5: %d %+v", st, cells)
	}
}
