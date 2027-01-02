// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"kinherd.dev/hub/node-linux/internal/hub"
	"kinherd.dev/hub/node-linux/internal/pkg"
	"kinherd.dev/hub/node-linux/internal/runtime"
	"kinherd.dev/hub/node-linux/internal/trust"
)

// fakeRuntime stands in for the inference runtime: loadErr fails every load, a run takes ms and answers runErr.
type fakeRuntime struct {
	loadErr, runErr error
	ms              float64
	loads           int
}

func fakeModels(t *testing.T) *fakeRuntime {
	f := &fakeRuntime{ms: 5}
	oldLoad, oldRun, oldRAM := loadModel, runModel, availableMB
	t.Cleanup(func() { loadModel, runModel, availableMB = oldLoad, oldRun, oldRAM })
	availableMB = func() int { return 1 << 20 }
	loadModel = func(p *pkg.Package, o runtime.LoadOptions) (*runtime.Model, error) {
		f.loads++
		if f.loadErr != nil {
			return nil, f.loadErr
		}
		return &runtime.Model{Pkg: p, Backend: "fake", Threads: o.Threads, Notes: "gpu skipped", First: true}, nil
	}
	runModel = func(*runtime.Model, context.Context, []byte) (*runtime.Result, error) {
		if f.runErr != nil {
			return nil, f.runErr
		}
		return &runtime.Result{Labels: []runtime.Label{{Label: "cat", Score: 1}}, RunnerMs: f.ms, Timings: runtime.Timings{"invoke": f.ms, "total": f.ms}}, nil
	}
	return f
}

// recipeHub is a hub's package store; while fail is set every request answers that.
type recipeHub struct {
	*httptest.Server
	mu    sync.Mutex
	fail  int
	files map[string][]byte // by file name
	asked int               // requests for a manifest
}

func (h *recipeHub) set(fail int) {
	h.mu.Lock()
	h.fail = fail
	h.mu.Unlock()
}

func (h *recipeHub) tries() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.asked
}

// recipeNode is twoKeyNode connected to a store that has pkg-c, applying recipes by itself.
func recipeNode(t *testing.T) (*Node, *recipeHub) {
	n, _, _ := twoKeyNode(t)
	return n, storeFor(t, n, testPackage(t, "pkg-c", seedKey(200)))
}

// storeFor connects n to a store with these files of pkg-c and lets it apply recipes by itself.
func storeFor(t *testing.T, n *Node, files map[string][]byte) *recipeHub {
	h := &recipeHub{files: files}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		defer h.mu.Unlock()
		b, ok := h.files[path.Base(r.URL.Path)]
		if path.Base(r.URL.Path) == pkg.ManifestName {
			h.asked++
		}
		switch {
		case h.fail != 0:
			w.WriteHeader(h.fail)
		case !ok || !strings.Contains(r.URL.Path, "/pkg-c/1.0/") || r.Header.Get("Authorization") != "Bearer sk-node":
			http.NotFound(w, r)
		default:
			_, _ = w.Write(b)
		}
	}))
	t.Cleanup(h.Close)
	n.Creds.WSURL = "ws" + strings.TrimPrefix(h.URL, "http") + "/v1/nodes/connect"
	on := true
	n.Settings.AutoApplyRecipes = &on
	return h
}

func signRecipe(t *testing.T, priv ed25519.PrivateKey, doc string) json.RawMessage {
	t.Helper()
	m, err := trust.ParseObject([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	c, err := trust.SignedBytes(m)
	if err != nil {
		t.Fatal(err)
	}
	m["signature"] = map[string]any{"keyId": pubKey(priv).KeyID, "sig": base64.StdEncoding.EncodeToString(ed25519.Sign(priv, c))}
	b, _ := json.Marshal(m)
	return b
}

// pushes sends recipe frames to a node and keeps the statuses it answers.
type pushes struct {
	mu   sync.Mutex
	sent []hub.RecipeStatus
}

func (p *pushes) send(v any) error {
	if s, ok := v.(hub.RecipeStatus); ok {
		p.mu.Lock()
		p.sent = append(p.sent, s)
		p.mu.Unlock()
	}
	return nil
}

func (p *pushes) statuses() (s []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, r := range p.sent {
		s = append(s, r.Recipe+" "+r.Status)
	}
	return s
}

// push sends the hub's list and waits until the node has nothing to apply at once.
func (p *pushes) push(n *Node, docs ...json.RawMessage) {
	frame, _ := json.Marshal(map[string]any{"type": "recipes", "recipes": docs})
	n.Frame(hub.TypeRecipes, frame, p.send)
	settle(n)
}

func settle(n *Node) {
	for range 1000 {
		on, up := n.connection()
		n.mu.Lock()
		busy := n.applying != "" || n.pendingRc != nil && n.serving.Load() && up && on.Equal(n.recipesOn) && !time.Now().Before(n.recipeAt)
		n.mu.Unlock()
		if !busy && n.applyMu.TryLock() {
			n.applyMu.Unlock()
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// due makes the waiting recipe's next try due now.
func due(n *Node) {
	n.mu.Lock()
	n.recipeAt = time.Time{}
	n.mu.Unlock()
}

const goodRecipe = `{"schema":1,"id":"r","version":1,"node":{"adapter":"linux","config":{"queueSize":7,"maxInFlight":3,"threads":2,"other":1}},
	"models":[{"id":"pkg-c","version":"1.0","accelerators":["cpu"],"tweaks":{"numThreads":3,"x":1}}],
	"verify":{"benchmark":{"model":"pkg-c","expect":{"p50InvokeMs":"<10","unknown":"<1"}}}}`

// A recipe installs its package, loads it with the tweaks, passes its benchmark and is reported; the model serves.
func TestRecipeApplies(t *testing.T) {
	n, h := recipeNode(t)
	fakeModels(t)
	var p pushes
	p.push(n, signRecipe(t, seedKey(200), goodRecipe))
	if got := p.statuses(); !slices.Equal(got, []string{"r applied"}) {
		t.Fatalf("sent %v %+v", got, p.sent)
	}
	for _, want := range []string{"node.config.other ignored", "tweak x not used", "gpu skipped", "p50 invoke 5.0 ms"} {
		if !strings.Contains(p.sent[0].Notes, want) {
			t.Errorf("notes %q lack %q", p.sent[0].Notes, want)
		}
	}
	if s := n.Settings; s.QueueSize != 7 || s.MaxInFlight != 3 || s.Threads != 2 {
		t.Errorf("settings %+v", s)
	}
	st := n.readRecipeState()
	if st.Status != "applied" || st.Models["pkg-c"].Threads != 3 || st.Try != nil {
		t.Errorf("state %+v", st)
	}
	if code, body := run(n, "pkg-c", false); code != 200 || !strings.Contains(body, "cat") {
		t.Errorf("run = %d %s", code, body)
	}
	p.push(n, signRecipe(t, seedKey(200), goodRecipe)) // again: it is applied
	if got := p.statuses(); len(got) != 1 || h.tries() != 1 {
		t.Errorf("sent %v, %d tries", got, h.tries())
	}
}

// version: 1 in a recipe's YAML reaches the node as a number.
func TestRecipeModelVersionNumber(t *testing.T) {
	for doc, want := range map[string]string{`"1.0"`: "1.0", `1`: "1", `1.5`: "1.5"} {
		var v modelVersion
		if err := json.Unmarshal([]byte(doc), &v); err != nil || string(v) != want {
			t.Errorf("%s = %q, %v", doc, v, err)
		}
	}
	var v modelVersion
	if json.Unmarshal([]byte(`{}`), &v) == nil {
		t.Error("an object is a version")
	}
	n, _ := recipeNode(t)
	fakeModels(t)
	var p pushes
	p.push(n, signRecipe(t, seedKey(200), `{"schema":1,"id":"num","version":1,"node":{"adapter":"linux"},"models":[{"id":"pkg-x","version":2}]}`))
	if got := p.statuses(); !slices.Equal(got, []string{"num failed"}) || !strings.Contains(p.sent[0].Notes, "404") {
		t.Errorf("the recipe was not read: %v %+v", got, p.sent)
	}
}

// "linux" is this node everywhere, "mac" only on a Mac; a newer schema or an unreadable recipe is reported once.
func TestRecipeForThisNode(t *testing.T) {
	doc := func(id, adapter string, schema string) string {
		return `{"schema":` + schema + `,"id":"` + id + `","version":1,"node":{"adapter":"` + adapter + `"},"models":[]}`
	}
	for _, x := range []struct {
		goos, doc string
		want      []string
	}{
		{"linux", doc("l", "linux", "1"), []string{"l applied"}},
		{"darwin", doc("l", "linux", "1"), []string{"l applied"}},
		{"darwin", doc("m", "mac", "1"), []string{"m applied"}},
		{"linux", doc("m", "mac", "1"), nil},
		{"linux", doc("a", "android", "1"), nil},
		{"linux", doc("s", "linux", "2"), []string{"s skipped"}},
		{"linux", `{"schema":2,"id":"s","version":1,"node":"new","models":{}}`, []string{"s skipped"}},
		{"linux", `{"schema":1,"id":"b","version":1,"node":{"adapter":"linux"},"models":[{"id":"x","version":[1]}]}`, []string{"b failed"}},
	} {
		n, _ := recipeNode(t)
		n.goos = x.goos
		var p pushes
		p.push(n, signRecipe(t, seedKey(200), x.doc))
		p.push(n, signRecipe(t, seedKey(200), x.doc)) // the next connect
		if got := p.statuses(); !slices.Equal(got, x.want) {
			t.Errorf("%s on %s: sent %v, want %v", x.doc, x.goos, got, x.want)
		}
	}
	// one that is not for this node does not hide the next
	n, _ := recipeNode(t)
	var p pushes
	p.push(n, signRecipe(t, seedKey(200), doc("s", "linux", "2")), signRecipe(t, seedKey(200), doc("l", "linux", "1")))
	if got := p.statuses(); !slices.Equal(got, []string{"s skipped", "l applied"}) {
		t.Errorf("sent %v", got)
	}
}

// A recipe that fails by itself is tried once, however often the hub sends it, until the node, its trusted keys or
// the recipe change.
func TestFailedRecipeIsTriedOnce(t *testing.T) {
	n, h := recipeNode(t)
	f := fakeModels(t)
	f.ms = 50 // the benchmark expects < 10
	var p pushes
	r := signRecipe(t, seedKey(200), goodRecipe)
	for range 4 {
		p.push(n, r)
	}
	if got := p.statuses(); !slices.Equal(got, []string{"r failed"}) || h.tries() != 1 || f.loads != 1 {
		t.Fatalf("sent %v, %d tries, %d loads", got, h.tries(), f.loads)
	}
	if m := n.Status().Recipe; !strings.Contains(m, "p50InvokeMs = 50.0, expected <10") || !strings.Contains(m, "not tried again") {
		t.Errorf("status %q", m)
	}
	n.Version = "test2" // an update of the node
	p.push(n, r)
	if h.tries() != 2 {
		t.Errorf("%d tries after an update", h.tries())
	}
	frame := func() { // a trust change
		_, ups := trustVector(t)
		b, _ := json.Marshal(map[string]any{"type": "trust", "updates": ups})
		n.Frame("trust", b, nil)
	}
	frame()
	p.push(n, r)
	if h.tries() != 3 {
		t.Errorf("%d tries after a trust change", h.tries())
	}
	f.ms = 5
	p.push(n, signRecipe(t, seedKey(200), strings.Replace(goodRecipe, `"version":1,`, `"version":2,`, 1)))
	if got := p.statuses(); got[len(got)-1] != "r applied" {
		t.Errorf("the next version: %v", got)
	}
}

// A recipe repaired under its old version (recipe push -replace) is tried at once: after a failure, while it waits
// for its next try, and when it comes while the old one is being applied.
func TestReplacedRecipeIsTried(t *testing.T) {
	old := signRecipe(t, seedKey(200), goodRecipe) // expects < 10
	repaired := signRecipe(t, seedKey(200), strings.Replace(goodRecipe, `"<10"`, `"<100"`, 1))
	if string(old) == string(repaired) {
		t.Fatal("the same recipe")
	}
	n, h := recipeNode(t)
	f := fakeModels(t)
	f.ms = 50
	var p pushes
	p.push(n, old)
	p.push(n, repaired)
	p.push(n, repaired)
	if got := p.statuses(); !slices.Equal(got, []string{"r failed", "r applied"}) || f.loads != 2 {
		t.Errorf("after a failure: sent %v, %d loads", got, f.loads)
	}

	n, h = recipeNode(t)
	h.set(503)
	p = pushes{}
	p.push(n, old)
	h.set(0)
	p.push(n, repaired)
	if got := p.statuses(); !slices.Equal(got, []string{"r failed", "r applied"}) {
		t.Errorf("while it waits: sent %v", got)
	}

	n, _ = recipeNode(t)
	p = pushes{}
	load, first := loadModel, true
	loadModel = func(pk *pkg.Package, o runtime.LoadOptions) (*runtime.Model, error) {
		if first {
			first = false
			frame, _ := json.Marshal(map[string]any{"type": "recipes", "recipes": []json.RawMessage{repaired}})
			n.Frame(hub.TypeRecipes, frame, p.send)
		}
		return load(pk, o)
	}
	frame, _ := json.Marshal(map[string]any{"type": "recipes", "recipes": []json.RawMessage{old}})
	n.Frame(hub.TypeRecipes, frame, p.send)
	for i := 0; i < 1000 && len(p.statuses()) < 2; i++ {
		n.startRecipe() // as the loop in Serve does
		time.Sleep(5 * time.Millisecond)
	}
	settle(n)
	if got := p.statuses(); !slices.Equal(got, []string{"r failed", "r applied"}) {
		t.Errorf("while the old one is applied: sent %v", got)
	}

	// the node was killed during the repaired one's try: status does not give the old one's reason for it
	n, _ = recipeNode(t)
	p.push(n, old)
	doc, _, err := n.Keys.VerifyJSON(repaired)
	if err != nil {
		t.Fatal(err)
	}
	r, _ := readRecipe(doc)
	st := n.readRecipeState()
	st.Try = &recipeTry{Doc: r.doc, Basis: n.recipeBasis(), Count: 1, At: time.Now(), Again: true}
	n.saveRecipeState(st)
	p.push(n, repaired)
	if m := n.Status().Recipe; !strings.Contains(m, "the last try did not end") {
		t.Errorf("status %q", m)
	}

	// one that cannot be read, replaced by one that cannot be read either: the hub gets the new reason, once
	p = pushes{}
	for _, models := range []string{"5", `"x"`, `"x"`} {
		p.push(n, signRecipe(t, seedKey(200), `{"schema":1,"id":"b","version":1,"models":`+models+`}`))
	}
	if got := p.statuses(); !slices.Equal(got, []string{"b failed", "b failed"}) {
		t.Errorf("unreadable: sent %v", got)
	}
}

// A hub that is down is asked again after a growing wait, also when the node starts meanwhile.
func TestRecipeWaitsForTheHub(t *testing.T) {
	n, h := recipeNode(t)
	fakeModels(t)
	h.set(503)
	var p pushes
	r := signRecipe(t, seedKey(200), goodRecipe)
	wait := func() time.Duration {
		n.mu.Lock()
		defer n.mu.Unlock()
		if n.pendingRc == nil {
			return 0
		}
		return time.Until(n.recipeAt).Round(time.Minute)
	}
	p.push(n, r)
	for i, want := range []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute, 2 * time.Hour, 6 * time.Hour, 6 * time.Hour} {
		if h.tries() != i+1 || wait() != want {
			t.Fatalf("after try %d: %d requests, next in %s, want %s", i+1, h.tries(), wait(), want)
		}
		p.push(n, r) // the hub's next push does not shorten the wait
		if h.tries() != i+1 || wait() != want {
			t.Fatalf("after a push: %d requests, next in %s", h.tries(), wait())
		}
		if i == 2 { // a restart keeps it too
			n2, err := New(n.Paths, n.Settings, n.Creds, n.Log, n.Version)
			if err != nil {
				t.Fatal(err)
			}
			n2.serving.Store(true)
			n = n2
			p.push(n, r)
			if h.tries() != i+1 || wait() != want {
				t.Fatalf("after a restart: %d requests, next in %s", h.tries(), wait())
			}
		}
		due(n)
		n.startRecipe()
		settle(n)
	}
	h.set(0)
	due(n)
	n.startRecipe()
	settle(n)
	if got := p.statuses(); got[len(got)-1] != "r applied" || wait() != 0 {
		t.Errorf("sent %v, next in %s", got, wait())
	}
	// the recipe is there before its package: the same wait, and the upload helps without a new version
	n, h = recipeNode(t)
	p = pushes{}
	store := h.files
	h.files = nil
	p.push(n, r)
	if m := n.Status().Recipe; wait() != time.Minute || !strings.Contains(m, "package not on the hub") || !strings.Contains(m, "next try") {
		t.Errorf("without its package: next in %s, status %q", wait(), m)
	}
	due(n)
	n.startRecipe()
	settle(n)
	if wait() != 5*time.Minute {
		t.Errorf("still without its package: next in %s", wait())
	}
	h.mu.Lock()
	h.files = store
	h.mu.Unlock()
	due(n)
	n.startRecipe()
	settle(n)
	if got := p.statuses(); !slices.Equal(got, []string{"r failed", "r failed", "r applied"}) {
		t.Errorf("with its package: sent %v", got)
	}
	// a file that is not the signed one: asking again does not help
	n, h = recipeNode(t)
	h.files = testPackageModel(t, "pkg-c", "another build", seedKey(200))
	h.files["m.tflite"] = []byte("another file")
	p.push(n, r)
	if m := n.Status().Recipe; wait() != 0 || !strings.Contains(m, "sha256 mismatch") || !strings.Contains(m, "not tried again") {
		t.Errorf("a wrong digest: next in %s, status %q", wait(), m)
	}
	// gone from the hub's list: no longer waiting
	n, h = recipeNode(t)
	h.set(503)
	p.push(n, r)
	p.push(n)
	if wait() != 0 {
		t.Error("a recipe the hub took back still waits")
	}
}

// What the hub lists while a try runs decides what comes after it: a recipe it took back is not tried again, a newer
// one is kept, and one it took back again does not come after all.
func TestRecipeListChangesWhileItApplies(t *testing.T) {
	old := signRecipe(t, seedKey(200), goodRecipe)
	newer := signRecipe(t, seedKey(200), strings.Replace(goodRecipe, `"version":1,`, `"version":2,`, 1))
	for _, x := range []struct {
		name    string
		answer  int // to the download of old
		lists   [][]json.RawMessage
		waits   json.RawMessage
		applied bool // old
	}{
		{"still there", 503, [][]json.RawMessage{{old}}, old, false},
		{"taken back", 503, [][]json.RawMessage{{}}, nil, false},
		{"taken back, no package", 404, [][]json.RawMessage{{}}, nil, false},
		{"taken back and there again", 503, [][]json.RawMessage{{}, {old}}, old, false},
		{"a newer one", 503, [][]json.RawMessage{{newer}}, newer, false},
		{"a newer one, taken back", 503, [][]json.RawMessage{{newer}, {old}}, old, false},
		{"a newer one, taken back, and the old one works", 0, [][]json.RawMessage{{newer}, {old}}, nil, true},
	} {
		n, h := recipeNode(t)
		fakeModels(t)
		h.set(x.answer)
		var p pushes
		frame := func(docs []json.RawMessage) {
			b, _ := json.Marshal(map[string]any{"type": "recipes", "recipes": docs})
			n.Frame(hub.TypeRecipes, b, p.send)
		}
		store, once := h.Config.Handler, sync.Once{}
		h.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			once.Do(func() {
				for _, l := range x.lists {
					frame(l)
				}
			})
			store.ServeHTTP(w, r)
		})
		n.serving.Store(false) // the newer one stays where it waits
		frame([]json.RawMessage{old})
		n.applyPendingRecipe()
		want := "r failed"
		if x.applied {
			want = "r applied"
		}
		if got := p.statuses(); !slices.Equal(got, []string{want}) {
			t.Errorf("%s: sent %v", x.name, got)
		}
		if string(n.pendingRc) != string(x.waits) {
			t.Errorf("%s: waiting %q, want %q", x.name, n.pendingRc, x.waits)
		}
		if m := n.Status().Recipe; strings.Contains(m, "next try") != (string(x.waits) == string(old)) {
			t.Errorf("%s: status %q", x.name, m)
		}
	}
}

// A try that never ended (the node was killed) counts, so a recipe that ends the node does not do so at every start.
func TestRecipeTryCountsFromItsStart(t *testing.T) {
	n, _ := recipeNode(t)
	fakeModels(t)
	during := recipeState{}
	load := loadModel
	loadModel = func(p *pkg.Package, o runtime.LoadOptions) (*runtime.Model, error) {
		during = n.readRecipeState()
		return load(p, o)
	}
	var p pushes
	p.push(n, signRecipe(t, seedKey(200), goodRecipe))
	if during.Try == nil || during.Try.Count != 1 || !during.Try.Again {
		t.Fatalf("state while it applies: %+v", during)
	}
	n.saveRecipeState(during) // as after a kill
	n.slots["pkg-c"].pkg.Manifest.Version = "0.9"
	p.push(n, signRecipe(t, seedKey(200), goodRecipe))
	if m := n.Status().Recipe; !strings.Contains(m, "the last try did not end") || len(p.statuses()) != 1 {
		t.Errorf("status %q, sent %v", m, p.statuses())
	}
}

// reconnected makes the next list the first one of a new connection.
func reconnected(n *Node) {
	n.mu.Lock()
	n.recipesOn = time.Unix(1, 0)
	n.mu.Unlock()
}

// What the hub hears with the first list of a connection: the last status, then why the other recipes are not for this
// node, so that the newest report of a recipe stays the one for its refused version.
func TestRecipeStatusWithEachConnection(t *testing.T) {
	n, _ := recipeNode(t)
	fakeModels(t)
	var p pushes
	good := signRecipe(t, seedKey(200), goodRecipe)
	newer := signRecipe(t, seedKey(200), `{"schema":2,"id":"r","version":2}`)
	for i, want := range [][]string{{"r skipped", "r applied"}, {"r applied", "r skipped"}} {
		p = pushes{}
		reconnected(n)
		p.push(n, newer, good)
		p.push(n, newer, good)
		if got := p.statuses(); !slices.Equal(got, want) {
			t.Errorf("connection %d: sent %v, want %v", i+1, got, want)
		}
	}

	again := func(what string) {
		t.Helper()
		p = pushes{}
		reconnected(n)
		p.push(n)
		if got := p.statuses(); len(got) != 0 {
			t.Errorf("%s: sent %v", what, got)
		}
	}
	st := n.readRecipeState()
	n.Creds.PairedAt = time.Now().Add(time.Minute).UTC().Format(time.RFC3339)
	again("paired anew since")
	n.Creds.PairedAt = ""
	st.Status = "unknown-signer"
	n.saveRecipeState(st)
	again("a status the hub does not know")
}

// A new connection's first list comes while the status goes out over the old, dead one.
func TestRecipeStatusWhileTheLinkChanges(t *testing.T) {
	n, _ := recipeNode(t)
	fakeModels(t)
	frame, _ := json.Marshal(map[string]any{"type": "recipes", "recipes": []json.RawMessage{signRecipe(t, seedKey(200), goodRecipe)}})
	var p pushes
	n.Frame(hub.TypeRecipes, frame, func(v any) error {
		if _, ok := v.(hub.RecipeStatus); ok {
			reconnected(n)
			n.Frame(hub.TypeRecipes, frame, p.send)
		}
		return nil
	})
	settle(n)
	if got := p.statuses(); !slices.Equal(got, []string{"r applied"}) {
		t.Errorf("sent %v", got)
	}
}

// A model that does not load fails the recipe and answers 503.
func TestRecipeLoadFails(t *testing.T) {
	n, _ := recipeNode(t)
	f := fakeModels(t)
	f.loadErr = errors.New("unsupported op")
	var p pushes
	p.push(n, signRecipe(t, seedKey(200), goodRecipe))
	if got := p.statuses(); !slices.Equal(got, []string{"r failed"}) || !strings.Contains(p.sent[0].Notes, "unsupported op") {
		t.Fatalf("sent %+v", p.sent)
	}
	if code, body := run(n, "pkg-c", false); code != 503 {
		t.Errorf("run = %d %s", code, body)
	}
}

// Too little free RAM passes: the recipe is tried again. The node's own memory budget does not change by itself.
func TestRecipeWaitsForRAM(t *testing.T) {
	n, _ := recipeNode(t)
	fakeModels(t)
	free := availableMB
	availableMB = func() int { return 10 }
	var p pushes
	p.push(n, signRecipe(t, seedKey(200), goodRecipe))
	if m := n.Status().Recipe; !strings.Contains(m, "only 10 MB of RAM available") || !strings.Contains(m, "next try") {
		t.Errorf("status %q", m)
	}
	availableMB = free
	due(n)
	n.startRecipe()
	settle(n)
	if got := p.statuses(); !slices.Equal(got, []string{"r failed", "r applied"}) {
		t.Errorf("with free RAM: sent %v", got)
	}

	n, _ = recipeNode(t)
	n.Settings.MemoryLimitMB = 0
	p.push(n, signRecipe(t, seedKey(200), goodRecipe))
	if m := n.Status().Recipe; !strings.Contains(m, "memory budget") || !strings.Contains(m, "not tried again") {
		t.Errorf("over the budget: status %q", m)
	}
}

// Too little free disk names both numbers and passes, for a picture model as for a chat model: nothing is written before.
func TestRecipeWaitsForDisk(t *testing.T) {
	old := diskFree
	t.Cleanup(func() { diskFree = old })
	for name, files := range map[string]map[string][]byte{
		"picture": testPackageModel(t, "pkg-c", "another build", seedKey(200)), "chat": chatPackage(t, "pkg-c", "1.0", seedKey(200), nil),
	} {
		urlModels(t, chatHandler(nil))
		fakeModels(t)
		n := chatNode(t, nil, nil)
		storeFor(t, n, files)
		serves(n, true)
		diskFree = func(string) (uint64, uint64, error) { return 1 << 30, 0, nil }
		var p pushes
		p.push(n, signRecipe(t, seedKey(200), goodRecipe))
		if m := n.Status().Recipe; !strings.Contains(m, "it needs 1 MB plus 1024 MB to spare, 1024 MB is free") || !strings.Contains(m, "next try") {
			t.Errorf("%s: status %q", name, m)
		}
		if ents, _ := os.ReadDir(n.Paths.Models()); len(ents) != 0 {
			t.Errorf("%s: left behind %v", name, ents)
		}
		diskFree = func(string) (uint64, uint64, error) { return 1<<30 + 1<<20, 0, nil }
		due(n)
		n.startRecipe()
		settle(n)
		if got := p.statuses(); !slices.Equal(got, []string{"r failed", "r applied"}) {
			t.Errorf("%s with room: sent %+v", name, p.sent)
		}
	}
}

// A revocation that arrives while the recipe's benchmark runs wins over "applied".
func TestRecipeRevokedWhileItApplies(t *testing.T) {
	n, _ := recipeNode(t)
	fakeModels(t)
	r := runModel
	runModel = func(m *runtime.Model, ctx context.Context, b []byte) (*runtime.Result, error) {
		if n.revList() == nil {
			now := time.Now()
			if _, err := n.acceptRevocations(revList(t, seedKey(200), 1, now.Add(-time.Minute), now.Add(time.Hour), nil, []map[string]any{{"id": "r", "version": 1}}), now); err != nil {
				t.Error(err)
			}
		}
		return r(m, ctx, b)
	}
	var p pushes
	p.push(n, signRecipe(t, seedKey(200), goodRecipe))
	if got := p.statuses(); !slices.Equal(got, []string{"r revoked"}) || n.readRecipeState().Status != "revoked" {
		t.Errorf("sent %v, state %+v", got, n.readRecipeState())
	}
}

// What a job answers when the model refuses the photo.
func TestRunErrors(t *testing.T) {
	n, _ := recipeNode(t)
	f := fakeModels(t)
	for err, want := range map[error]int{runtime.ErrTooLarge: 413, runtime.ErrDecode: 415, errors.New("x"): 500} {
		f.runErr = err
		if code, body := run(n, "pkg-c", false); code != want {
			t.Errorf("%v: %d %s, want %d", err, code, body, want)
		}
	}
}

// Automatic recipes off: skipped, said once.
func TestRecipeSkippedWithoutConsent(t *testing.T) {
	n, h := recipeNode(t)
	n.Settings.AutoApplyRecipes = nil
	var p pushes
	r := signRecipe(t, seedKey(200), goodRecipe)
	p.push(n, r)
	p.push(n, r)
	if got := p.statuses(); !slices.Equal(got, []string{"r skipped"}) || h.tries() != 0 {
		t.Errorf("sent %v, %d tries", got, h.tries())
	}
	if _, err := os.Stat(filepath.Join(n.Paths.State, "recipes.json")); err != nil {
		t.Error(err)
	}
}

// The link drops while a recipe applies: the results of its benchmark reach the hub with the next welcome, once.
func TestBenchmarkAfterTheLinkWasDown(t *testing.T) {
	h := newLinkHub(t, false)
	h.files = testPackage(t, "pkg-c", seedKey(200))
	n := servingNode(t, h)
	on := true
	n.Settings.AutoApplyRecipes = &on
	fakeModels(t)
	c, load := (*websocket.Conn)(nil), loadModel
	loadModel = func(p *pkg.Package, o runtime.LoadOptions) (*runtime.Model, error) {
		h.set(true, nil)
		c.CloseNow()
		wait(t, "the lost link", func() bool { return n.link.Load().Status().State == hub.StateBackoff })
		return load(p, o)
	}
	serve(t, n)
	c = <-h.conns
	h.send(c, recipesFrame(t, goodRecipe))
	wait(t, "the end of the try", func() bool { return n.readRecipeState().Status == "applied" })
	h.set(false, nil)
	c = <-h.conns
	bench := func(m map[string]any) bool { return m["type"] == "benchmark" }
	if r := h.next("benchmark", bench)["results"].([]any)[0].(map[string]any); r["model"] != "pkg-c" || r["status"] != "works" {
		t.Errorf("result %v", r)
	}
	if again := n.DueBenchmarks(false); len(again) != 0 {
		t.Errorf("due again: %v", again)
	}
}
