// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/pkg"
	"kinherd.dev/hub/node-linux/internal/runtime"
	"kinherd.dev/hub/node-linux/internal/trust"
)

// seedKey is one of the shared vector's throwaway keys (seed first, first+1, …).
func seedKey(first byte) ed25519.PrivateKey {
	seed := make([]byte, 32)
	for i := range seed {
		seed[i] = first + byte(i)
	}
	return ed25519.NewKeyFromSeed(seed)
}

func pubKey(priv ed25519.PrivateKey) trust.Key {
	pub := priv.Public().(ed25519.PublicKey)
	return trust.Key{KeyID: trust.KeyID(pub), PublicKey: base64.StdEncoding.EncodeToString(pub)}
}

// testPackage is a tiny classifier package id@1.0 signed by priv: its files by name.
func testPackage(t *testing.T, id string, priv ed25519.PrivateKey) map[string][]byte {
	t.Helper()
	return testPackageModel(t, id, "TFL3 not really a model "+id, priv)
}

func testPackageModel(t *testing.T, id, content string, priv ed25519.PrivateKey) map[string][]byte {
	t.Helper()
	model, labels := []byte(content), []byte("cat\ndog\n")
	h := func(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }
	doc := map[string]any{"schema": 1, "id": id, "version": "1.0", "task": "image-classification", "file": "m.tflite", "sha256": h(model),
		"runtime": "litert", "accelerators": []any{"cpu"},
		"input":    map[string]any{"kind": "image", "size": 8, "preprocess": "center-crop", "layout": "NHWC", "dtype": "uint8"},
		"output":   map[string]any{"kind": "labels", "labels": "labels.txt", "labelsSha256": h(labels), "topK": 2},
		"memoryMB": 1}
	c, err := trust.SignedBytes(doc)
	if err != nil {
		t.Fatal(err)
	}
	doc["signature"] = map[string]any{"keyId": pubKey(priv).KeyID, "sig": base64.StdEncoding.EncodeToString(ed25519.Sign(priv, c))}
	mf, _ := json.MarshalIndent(doc, "", "  ")
	return map[string][]byte{pkg.ManifestName: mf, "m.tflite": model, "labels.txt": labels}
}

func writePackage(t *testing.T, root, id string, files map[string][]byte) {
	t.Helper()
	dir := filepath.Join(root, id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, b := range files {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// markLoaded stands in for the runtime (no model file here is real): the slot serves.
func markLoaded(n *Node) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, s := range n.slots {
		s.model, s.state, s.err = &runtime.Model{Backend: "test"}, "loaded", ""
		n.usedMemMB.Add(int64(s.pkg.Manifest.MemoryMB))
	}
}

func modelIDs(n *Node) string {
	var ids []string
	for _, m := range n.Models(true) {
		ids = append(ids, m.ID)
	}
	return strings.Join(ids, ",")
}

// A trust update that removes a key (the shared vector: update 2 removes A) unloads and quarantines A's package at
// once, drops it from the hub's model list and stops A's recipe; C's package is untouched. After a restart it stays
// in quarantine, and installing it again signed by a trusted key works.
func TestTrustUpdateQuarantinesRemovedKey(t *testing.T) {
	pinned, ups := trustVector(t)
	a, b, c := seedKey(1), seedKey(100), seedKey(200)
	if pubKey(a).KeyID != pinned[0].KeyID {
		t.Fatalf("vector key A is %s, want %s", pubKey(a).KeyID, pinned[0].KeyID)
	}
	dir := t.TempDir()
	p := config.Paths{Config: filepath.Join(dir, "c"), Data: filepath.Join(dir, "d"), State: filepath.Join(dir, "s")}
	creds := &config.Credentials{Publishers: []trust.Key{pinned[0], pubKey(c)}, PairedAt: "2026-11-01T00:00:00Z", Token: "sk-node"}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	root := p.Models()
	writePackage(t, root, "pkg-a", testPackage(t, "pkg-a", a))
	writePackage(t, root, "pkg-c", testPackage(t, "pkg-c", c))

	n, err := New(p, config.Defaults(), creds, log, "test")
	if err != nil {
		t.Fatal(err)
	}
	n.LoadInstalled()
	if len(n.slots) != 2 || len(n.rejected) != 0 {
		t.Fatalf("slots %d, rejected %v", len(n.slots), n.rejected)
	}
	markLoaded(n)
	n.serving.Store(true)
	if got := modelIDs(n); got != "pkg-a,pkg-c" {
		t.Fatalf("models before = %s", got)
	}
	n.saveRecipeState(recipeState{ID: "r", Version: 1, Status: "applied", SignedBy: pinned[0].KeyID, At: time.Now(),
		Models: map[string]runtime.LoadOptions{"pkg-c": {Threads: 2}}})

	frame, _ := json.Marshal(map[string]any{"type": "trust", "updates": ups})
	n.Frame("trust", frame, nil)

	if ids := n.Keys.IDs(); len(ids) != 2 || ids[0] != pubKey(b).KeyID && ids[1] != pubKey(b).KeyID {
		t.Fatalf("keyring after the chain: %v", ids)
	}
	if got := modelIDs(n); got != "pkg-c" {
		t.Errorf("models after = %s (want pkg-c only)", got)
	}
	if n.usedMemMB.Load() != 1 {
		t.Errorf("memory in use = %d MB", n.usedMemMB.Load())
	}
	if st, _, _ := n.Run(context.Background(), "pkg-a", "image/jpeg", []byte{1}); st != 404 {
		t.Errorf("job for the quarantined model = %d", st)
	}
	if _, err := os.Stat(filepath.Join(root, "pkg-a")); !os.IsNotExist(err) {
		t.Errorf("pkg-a still installed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "pkg-c", pkg.ManifestName)); err != nil {
		t.Errorf("pkg-c touched: %v", err)
	}
	q := n.Status().Quarantined
	if len(q) != 1 || q[0].ID != "pkg-a" || q[0].Version != "1.0" || q[0].KeyID != pinned[0].KeyID ||
		!strings.HasPrefix(filepath.Base(q[0].Dir), "pkg-a@1.0-") || filepath.Dir(q[0].Dir) != pkg.QuarantineDir(root) {
		t.Fatalf("quarantine = %+v", q)
	}
	if _, err := os.Stat(filepath.Join(q[0].Dir, "m.tflite")); err != nil {
		t.Errorf("quarantined files: %v", err)
	}
	rs := n.readRecipeState()
	if rs.Status != "revoked" || rs.Models != nil || !strings.Contains(n.Status().Recipe, "revoked") {
		t.Errorf("recipe after = %+v (%s)", rs, n.Status().Recipe)
	}

	// restart: the quarantined package is not scanned or loaded
	n2, err := New(p, config.Defaults(), creds, log, "test")
	if err != nil {
		t.Fatal(err)
	}
	n2.LoadInstalled()
	if len(n2.slots) != 1 || n2.slots["pkg-c"] == nil || len(n2.rejected) != 0 {
		t.Fatalf("after restart: slots %v, rejected %v", n2.slots, n2.rejected)
	}
	if q := n2.Status().Quarantined; len(q) != 1 {
		t.Errorf("quarantine after restart = %+v", q)
	}

	// installing it again, now signed by the trusted key B, works
	files := testPackage(t, "pkg-a", b)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, ok := files[strings.TrimPrefix(r.URL.Path, "/v1/packages/pkg-a/1.0/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(f)
	}))
	defer srv.Close()
	in := &pkg.Installer{HTTP: srv.Client(), Base: srv.URL, Token: "sk-node", Root: root, Keys: n2.Keys}
	if changed, note, err := in.Install(context.Background(), "pkg-a", "1.0"); err != nil || !changed {
		t.Fatalf("reinstall: %v %v %s", changed, err, note)
	}
	n3, _ := New(p, config.Defaults(), creds, log, "test")
	n3.LoadInstalled()
	if s := n3.slots["pkg-a"]; s == nil || s.pkg.SignedBy != pubKey(b).KeyID {
		t.Fatalf("reinstalled package not loaded: %v %v", n3.slots, n3.rejected)
	}
	if q := n3.Status().Quarantined; len(q) != 1 {
		t.Errorf("the old copy stays in quarantine: %+v", q)
	}
}

// A key dropped while the node was stopped (here: paired again without it) is caught at the next start, before
// its packages load.
func TestKeyDroppedWhileStoppedQuarantinesAtStart(t *testing.T) {
	a, c := seedKey(1), seedKey(200)
	dir := t.TempDir()
	p := config.Paths{Config: filepath.Join(dir, "c"), Data: filepath.Join(dir, "d"), State: filepath.Join(dir, "s")}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	writePackage(t, p.Models(), "pkg-a", testPackage(t, "pkg-a", a))
	writePackage(t, p.Models(), "pkg-c", testPackage(t, "pkg-c", c))
	n, _ := New(p, config.Defaults(), &config.Credentials{Publishers: []trust.Key{pubKey(a), pubKey(c)}}, log, "test")
	n.LoadInstalled()
	if len(n.slots) != 2 {
		t.Fatalf("slots %v rejected %v", n.slots, n.rejected)
	}
	n2, _ := New(p, config.Defaults(), &config.Credentials{Publishers: []trust.Key{pubKey(c)}}, log, "test")
	n2.LoadInstalled()
	if len(n2.slots) != 1 || n2.slots["pkg-c"] == nil {
		t.Fatalf("slots %v rejected %v", n2.slots, n2.rejected)
	}
	if q := n2.Status().Quarantined; len(q) != 1 || q[0].ID != "pkg-a" {
		t.Fatalf("quarantine = %+v", q)
	}
	// trusting A again does not bring the quarantined copy back by itself, and A is no longer revoked
	n3, _ := New(p, config.Defaults(), &config.Credentials{Publishers: []trust.Key{pubKey(a), pubKey(c)}}, log, "test")
	n3.LoadInstalled()
	if len(n3.slots) != 1 {
		t.Errorf("slots %v", n3.slots)
	}
	b, _ := os.ReadFile(n3.revocationsPath())
	if strings.Contains(string(b), `"revoked"`) {
		t.Errorf("publisher-keys.json = %s", b)
	}
}

// twoKeyNode: packages pkg-a (key A) and pkg-c (key C) loaded and served by a node trusting A and C.
func twoKeyNode(t *testing.T) (*Node, config.Paths, *config.Credentials) {
	t.Helper()
	pinned, _ := trustVector(t)
	a, c := seedKey(1), seedKey(200)
	dir := t.TempDir()
	p := config.Paths{Config: filepath.Join(dir, "c"), Data: filepath.Join(dir, "d"), State: filepath.Join(dir, "s")}
	creds := &config.Credentials{Publishers: []trust.Key{pinned[0], pubKey(c)}, PairedAt: "2026-11-01T00:00:00Z", Token: "sk-node"}
	writePackage(t, p.Models(), "pkg-a", testPackage(t, "pkg-a", a))
	writePackage(t, p.Models(), "pkg-c", testPackage(t, "pkg-c", c))
	n, err := New(p, config.Defaults(), creds, slog.New(slog.NewTextHandler(io.Discard, nil)), "test")
	if err != nil {
		t.Fatal(err)
	}
	n.LoadInstalled()
	markLoaded(n)
	n.serving.Store(true)
	if got := modelIDs(n); got != "pkg-a,pkg-c" {
		t.Fatalf("models before = %s", got)
	}
	return n, p, creds
}

func removeA(t *testing.T, n *Node) {
	t.Helper()
	_, ups := trustVector(t)
	frame, _ := json.Marshal(map[string]any{"type": "trust", "updates": ups})
	n.Frame("trust", frame, nil)
}

// Enforcement does not depend on publisher-keys.json: deleted or corrupt, the removed key's package stops at once
// and never loads again (it is only not moved to quarantine).
func TestRemovedKeyFailsClosedWithoutRecord(t *testing.T) {
	for _, mode := range []string{"deleted", "corrupt"} {
		t.Run(mode, func(t *testing.T) {
			n, p, creds := twoKeyNode(t)
			path := n.revocationsPath()
			if mode == "deleted" {
				os.Remove(path)
			} else {
				os.WriteFile(path, []byte("{corrupt"), 0o600)
			}
			removeA(t, n)
			if got := modelIDs(n); got != "pkg-c" {
				t.Errorf("models = %s", got)
			}
			if mode == "corrupt" {
				if b, err := os.ReadFile(path + ".bad"); err != nil || string(b) != "{corrupt" {
					t.Errorf("corrupt record not kept aside: %v %q", err, b)
				}
			}
			n2, _ := New(p, config.Defaults(), creds, n.Log, "test")
			n2.LoadInstalled()
			if n2.slots["pkg-a"] != nil || n2.slots["pkg-c"] == nil || !strings.Contains(n2.rejected["pkg-a"], "not trusted") {
				t.Errorf("after restart: slots %v rejected %v", n2.slots, n2.rejected)
			}
		})
	}
}

// A quarantine move that fails leaves the package refused and shown in status.
func TestFailedQuarantineMoveIsNotLoaded(t *testing.T) {
	n, p, creds := twoKeyNode(t)
	if err := os.WriteFile(pkg.QuarantineDir(p.Models()), []byte("in the way"), 0o600); err != nil {
		t.Fatal(err)
	}
	removeA(t, n)
	if got := modelIDs(n); got != "pkg-c" {
		t.Errorf("models = %s", got)
	}
	if _, err := os.Stat(filepath.Join(p.Models(), "pkg-a")); err != nil {
		t.Fatalf("the failed move removed the package: %v", err)
	}
	if why := n.Status().Rejected["pkg-a"]; !strings.Contains(why, "quarantine failed") {
		t.Errorf("status rejected = %v", n.Status().Rejected)
	}
	n2, _ := New(p, config.Defaults(), creds, n.Log, "test")
	n2.LoadInstalled()
	if n2.slots["pkg-a"] != nil {
		t.Error("pkg-a loaded after restart")
	}
}

// A trust update while a recipe installs: the package stops serving at once, unloading waits for the install.
func TestTrustChangeDuringRecipeInstall(t *testing.T) {
	n, _, _ := twoKeyNode(t)
	n.enforceMu.Lock() // a recipe install is running
	removeA(t, n)
	if got := modelIDs(n); got != "pkg-c" {
		t.Errorf("models while the install runs = %s", got)
	}
	if st, _, _ := n.Run(context.Background(), "pkg-a", "image/jpeg", []byte{1}); st != 503 {
		t.Errorf("job while the install runs = %d", st)
	}
	n.mu.Lock()
	still := n.slots["pkg-a"] != nil
	n.mu.Unlock()
	if !still {
		t.Error("enforcement ran in the middle of the install")
	}
	n.enforceMu.Unlock()
	for i := 0; i < 200; i++ {
		n.mu.Lock()
		gone := n.slots["pkg-a"] == nil
		n.mu.Unlock()
		if gone {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Error("pkg-a not unloaded after the install")
}

// A local edit of trust.json takes effect while the node runs.
func TestTrustJSONEditReloads(t *testing.T) {
	n, p, creds := twoKeyNode(t)
	f := TrustFile{PairedAt: creds.PairedAt, State: trust.State{Keys: []trust.Key{pubKey(seedKey(200))}, Serial: 0}}
	if err := config.WriteJSON(TrustPath(p), f); err != nil {
		t.Fatal(err)
	}
	n.reloadTrust()
	if ids := n.Keys.IDs(); len(ids) != 1 || ids[0] != pubKey(seedKey(200)).KeyID {
		t.Fatalf("keys after the edit: %v", ids)
	}
	if got := modelIDs(n); got != "pkg-c" {
		t.Errorf("models = %s", got)
	}
	if q := n.Status().Quarantined; len(q) != 1 || q[0].ID != "pkg-a" {
		t.Errorf("quarantine = %+v", q)
	}
}

// recipes.json from before the signer was kept: its tweaks are dropped and it is applied again when sent.
func TestOldRecipeStateWithoutSigner(t *testing.T) {
	n, _, _ := twoKeyNode(t)
	n.saveRecipeState(recipeState{ID: "r", Version: 1, Status: "applied", At: time.Now(), Models: map[string]runtime.LoadOptions{"pkg-c": {Threads: 2}}})
	n.enforceTrust()
	if st := n.readRecipeState(); st.Models != nil || st.Status != "unknown-signer" {
		t.Errorf("state = %+v", st)
	}
	if o := n.loadRecipeTweaks(); len(o) != 0 {
		t.Errorf("tweaks = %v", o)
	}
}

// A reload of trust.json racing a removing trust update never puts the removed key back.
func TestTrustReloadRacesUpdate(t *testing.T) {
	for i := 0; i < 20; i++ {
		n, _, _ := twoKeyNode(t)
		a := pubKey(seedKey(1)).KeyID
		done := make(chan struct{})
		go func() {
			defer close(done)
			for j := 0; j < 50; j++ {
				n.mu.Lock()
				n.trustStamp = "stale" // as if trust.json changed on disk
				n.mu.Unlock()
				n.reloadTrust()
			}
		}()
		removeA(t, n)
		<-done
		n.mu.Lock()
		n.trustStamp = "stale"
		n.mu.Unlock()
		n.reloadTrust()
		if n.Keys.Has(a) {
			t.Fatalf("run %d: the removed key is trusted again: %v", i, n.Keys.IDs())
		}
	}
}

// A corrupt trust.json at start after updates were applied: never the pinned keys (they include the removed one);
// the last good copy only if it is as new; otherwise no key until the hub's chain gets back to that serial.
func TestCorruptTrustJSONAtStart(t *testing.T) {
	n, p, creds := twoKeyNode(t)
	_, ups := trustVector(t)
	frame1, _ := json.Marshal(map[string]any{"type": "trust", "updates": ups[:1]})
	n.Frame("trust", frame1, nil) // serial 1 (adds B), then serial 2 (removes A): trust.json.prev holds serial 1
	removeA(t, n)
	a, b := pubKey(seedKey(1)).KeyID, pubKey(seedKey(100)).KeyID
	if n.Keys.Has(a) || !n.Keys.Has(b) {
		t.Fatalf("keys after the chain: %v", n.Keys.IDs())
	}
	if err := os.WriteFile(TrustPath(p), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	n2, _ := New(p, config.Defaults(), creds, n.Log, "test")
	if n2.Keys.Len() != 0 {
		t.Fatalf("trusted with a corrupt trust.json and an older copy: %v", n2.Keys.IDs())
	}
	n2.LoadInstalled()
	if len(n2.slots) != 0 {
		t.Errorf("signed packages loaded while trust is unknown: %v", n2.slots)
	}
	// the hub resends the chain: replayed from the pinned keys up to serial 2, trust is back (without A)
	frame, _ := json.Marshal(map[string]any{"type": "trust", "updates": ups})
	n2.Frame("trust", frame, nil)
	if n2.Keys.Has(a) || !n2.Keys.Has(b) || !n2.Keys.Has(pubKey(seedKey(200)).KeyID) {
		t.Fatalf("keys after the chain was resent: %v", n2.Keys.IDs())
	}
	// a part of the chain that does not reach serial 2 is not enough
	os.WriteFile(TrustPath(p), []byte("{corrupt"), 0o600)
	os.Remove(TrustPath(p) + ".prev")
	n3, _ := New(p, config.Defaults(), creds, n.Log, "test")
	n3.Frame("trust", frame1, nil)
	if n3.Keys.Len() != 0 {
		t.Errorf("trusted after only serial 1: %v", n3.Keys.IDs())
	}
	// a deleted trust.json is the same
	os.Remove(TrustPath(p))
	if st := LoadTrust(p, creds, n.Log); len(st.Keys) != 0 {
		t.Errorf("deleted trust.json fell back to %v", keyIDs(st.Keys))
	}
	// with a good copy as new as the applied serial, it is used
	n2.Frame("trust", frame, nil) // nothing new: n2 holds serial 2 in memory, but trust.json is gone
	os.Remove(TrustPath(p))
	ApplyTrust(p, creds, []json.RawMessage(ups), time.Now(), n.Log)
	good, _ := os.ReadFile(TrustPath(p))
	os.WriteFile(TrustPath(p)+".prev", good, 0o600)
	os.WriteFile(TrustPath(p), []byte("{corrupt"), 0o600)
	if st := LoadTrust(p, creds, n.Log); st.Serial != 2 || len(st.Keys) != 2 {
		t.Errorf("good copy not used: %+v", st)
	}
}

// After a serial above 0 was applied, no damaged or doctored trust state falls back to the pinned keys.
func TestTrustStateNeverFallsBackAfterUpdates(t *testing.T) {
	n, p, creds := twoKeyNode(t)
	removeA(t, n) // serial 2
	good, _ := os.ReadFile(TrustPath(p))
	older, _ := json.Marshal(TrustFile{PairedAt: creds.PairedAt, State: trust.State{Keys: creds.Publishers, Serial: 1}})
	other, _ := json.Marshal(TrustFile{PairedAt: "1999-01-01T00:00:00Z", State: trust.State{Keys: creds.Publishers, Serial: 9}})
	empty, _ := json.Marshal(TrustFile{PairedAt: creds.PairedAt, State: trust.State{Serial: 2}})
	for name, content := range map[string][]byte{"{}": []byte("{}"), "null": []byte("null"), "no keys": empty,
		"other pairing": other, "older serial": older} {
		os.Remove(TrustPath(p) + ".prev")
		os.WriteFile(TrustPath(p), content, 0o600)
		if st := LoadTrust(p, creds, n.Log); len(st.Keys) != 0 {
			t.Errorf("%s: trusted %v", name, keyIDs(st.Keys))
		}
	}
	// a trust-serial.json that does not parse locks too
	os.WriteFile(TrustPath(p), good, 0o600)
	os.WriteFile(trustSerialPath(p), []byte("{bad"), 0o600)
	if st := LoadTrust(p, creds, n.Log); st.Serial != 2 || len(st.Keys) != 2 {
		t.Errorf("a good trust.json above the unknown serial should still load: %+v", st)
	}
	os.Remove(TrustPath(p))
	if st := LoadTrust(p, creds, n.Log); len(st.Keys) != 0 {
		t.Errorf("unreadable trust-serial.json and no trust.json: trusted %v", keyIDs(st.Keys))
	}
	// the chain from the hub brings it back
	_, ups := trustVector(t)
	if st, changed, err := ApplyTrust(p, creds, ups, time.Now(), n.Log); err != nil || !changed || st.Serial != 2 {
		t.Errorf("chain after a lock: %+v %v %v", st, changed, err)
	}
}

// A node upgraded with a trust.json above serial 0 and no trust-serial.json records it at start, so a later loss
// of trust.json locks instead of falling back to the pinned keys.
func TestTrustSerialBootstrap(t *testing.T) {
	n, p, creds := twoKeyNode(t)
	removeA(t, n)
	os.Remove(trustSerialPath(p)) // as before this version
	if st := LoadTrust(p, creds, n.Log); st.Serial != 2 {
		t.Fatalf("trust.json not used: %+v", st)
	}
	if _, err := os.Stat(trustSerialPath(p)); err != nil {
		t.Fatalf("trust-serial.json not written: %v", err)
	}
	os.Remove(TrustPath(p))
	os.Remove(TrustPath(p) + ".prev")
	if st := LoadTrust(p, creds, n.Log); len(st.Keys) != 0 {
		t.Errorf("fell back to %v", keyIDs(st.Keys))
	}
}
