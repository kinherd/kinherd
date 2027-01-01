// SPDX-License-Identifier: Apache-2.0

package update

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"kinherd.dev/hub/node-linux/internal/hub"
	"kinherd.dev/hub/node-linux/internal/trust"
)

// fakeHub serves a signed manifest for release name/version and its files.
type fakeHub struct {
	*httptest.Server
	manifest atomic.Value // []byte
	files    map[string][]byte
	hits     atomic.Int32
}

func script(version string) []byte {
	return []byte("#!/bin/sh\nif [ \"$1\" = version ]; then echo " + version + "; exit 0; fi\n" +
		"echo \"$@\" > \"$(dirname \"$0\")/trial-args\"\n[ -z \"$TRIAL_SLEEP\" ] || exec sleep \"$TRIAL_SLEEP\"\nexit ${TRIAL_EXIT:-0}\n")
}

func sum(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func sign(t *testing.T, priv ed25519.PrivateKey, doc map[string]any) []byte {
	t.Helper()
	b, _ := json.Marshal(doc)
	parsed, err := trust.ParseObject(b)
	if err != nil {
		t.Fatal(err)
	}
	c, err := trust.SignedBytes(parsed)
	if err != nil {
		t.Fatal(err)
	}
	parsed["signature"] = map[string]any{"keyId": trust.KeyID(priv.Public().(ed25519.PublicKey)), "sig": base64.StdEncoding.EncodeToString(ed25519.Sign(priv, c))}
	out, _ := json.Marshal(parsed)
	return out
}

func newFakeHub(t *testing.T, priv ed25519.PrivateKey, version string, files map[string][]byte, edit func(doc map[string]any)) *fakeHub {
	t.Helper()
	h := &fakeHub{files: files}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.hits.Add(1)
		if r.URL.Path == "/updates/manifest.json" {
			w.Write(h.manifest.Load().([]byte))
			return
		}
		name := strings.TrimPrefix(r.URL.Path, "/downloads/node-v"+version+"/")
		if b, ok := h.files[name]; ok {
			w.Write(b)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(h.Close)
	h.setManifest(t, priv, version, edit)
	return h
}

func (h *fakeHub) setManifest(t *testing.T, priv ed25519.PrivateKey, version string, edit func(doc map[string]any)) {
	var arts []any
	for name, b := range h.files {
		kind, plat := "node", "linux-amd64"
		if strings.HasSuffix(name, ".so") {
			kind = "tflite"
		}
		arts = append(arts, map[string]any{"name": name, "kind": kind, "platform": plat, "url": "/downloads/node-v" + version + "/" + name,
			"sha256": sum(b), "size": len(b)})
	}
	doc := map[string]any{"type": "update", "schema": 1, "channel": "stable", "release": "node-v" + version, "version": version,
		"publishedAt": "2026-11-19T12:00:00Z", "artifacts": arts, "notes": "better"}
	if edit != nil {
		edit(doc)
	}
	h.manifest.Store(sign(t, priv, doc))
}

type fixture struct {
	u    *Updater
	priv ed25519.PrivateKey
	dir  string
}

func setup(t *testing.T, running string) *fixture {
	t.Helper()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	keys, _ := trust.NewKeyring([]trust.Key{{PublicKey: base64.StdEncoding.EncodeToString(pub)}})
	dir := t.TempDir()
	exe := filepath.Join(dir, "bin", "kinherd-node")
	lib := filepath.Join(dir, "lib", LibName)
	os.MkdirAll(filepath.Dir(exe), 0o755)
	os.MkdirAll(filepath.Dir(lib), 0o755)
	os.WriteFile(exe, script(running), 0o755)
	os.WriteFile(lib, []byte("old lib"), 0o644)
	u := &Updater{StateDir: filepath.Join(dir, "state"), Exe: exe, Lib: lib, Version: running, Channel: "stable", Platform: "linux-amd64",
		Keys: func() *trust.Keyring { return keys }, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	return &fixture{u: u, priv: priv, dir: dir}
}

func (f *fixture) serve(h *fakeHub) {
	f.u.Sources = func() []Source {
		return []Source{{Base: "http://127.0.0.1:1", Via: "lan"}, {Base: h.URL, Via: "public"}}
	}
}

func TestSources(t *testing.T) {
	got := Sources([]hub.Endpoint{{URL: "wss://192.168.1.5:8443/v1/nodes/connect", CertSHA256: "aa"}, {URL: "wss://192.168.1.5:8443/x"}},
		"wss://ai.example.org/v1/nodes/connect", "https://ai.example.org", "")
	if len(got) != 2 || got[0].Base != "https://192.168.1.5:8443" || got[0].Pin != "aa" || got[0].Via != "lan" || got[1].Base != "https://ai.example.org" {
		t.Fatalf("sources = %+v", got)
	}
}

func TestCheckPrepareTrialInstall(t *testing.T) {
	f := setup(t, "0.1.0")
	h := newFakeHub(t, f.priv, "0.2.0", map[string][]byte{"kinherd-node-linux-amd64": script("0.2.0"), "libtensorflowlite_c-linux-amd64.so": []byte("new lib")}, nil)
	f.serve(h)
	ctx := context.Background()
	c, err := f.u.Check(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if c.Manifest.Version != "0.2.0" || c.Source.Base != h.URL || c.Lib == nil {
		t.Fatalf("candidate = %+v", c)
	}
	if st := LoadState(f.u.StateDir); st.Available != "0.2.0" || st.LastCheck.IsZero() {
		t.Fatalf("state = %+v", st)
	}
	s, err := f.u.Prepare(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.u.Trial(ctx, s, TrialOptions{Args: []string{"--always", "--update-trial", "9s"}, RequireModel: true, Timeout: 5 * time.Second}); err != nil {
		t.Fatal(err)
	}
	args, _ := os.ReadFile(filepath.Join(s.Dir, "trial-args"))
	if strings.TrimSpace(string(args)) != "run --always --update-trial 5s --update-trial-model" {
		t.Fatalf("trial args %q", args)
	}
	if err := f.u.Install(s); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(f.u.Exe); string(b) != string(script("0.2.0")) {
		t.Fatal("binary not swapped")
	}
	if b, _ := os.ReadFile(f.u.Exe + ".prev"); string(b) != string(script("0.1.0")) {
		t.Fatal("previous binary not kept")
	}
	if b, _ := os.ReadFile(f.u.Lib); string(b) != "new lib" {
		t.Fatal("library not swapped")
	}
	st := LoadState(f.u.StateDir)
	if st.Installed == nil || st.Installed.Version != "0.2.0" || st.Installed.Previous != "0.1.0" || !st.Installed.Lib {
		t.Fatalf("installed = %+v", st.Installed)
	}

	// the new version starts but never reaches the hub: after MaxStarts the previous one is back
	f.u.Version = "0.2.0"
	for i := 0; i < MaxStarts; i++ {
		if rolled, err := f.u.Started(); rolled || err != nil {
			t.Fatalf("start %d: %v %v", i, rolled, err)
		}
	}
	if rolled, err := f.u.Started(); !rolled || err != nil {
		t.Fatalf("no rollback: %v", err)
	}
	if b, _ := os.ReadFile(f.u.Exe); string(b) != string(script("0.1.0")) {
		t.Fatal("binary not rolled back")
	}
	if b, _ := os.ReadFile(f.u.Lib); string(b) != "old lib" {
		t.Fatal("library not rolled back")
	}
	if st := LoadState(f.u.StateDir); st.Bad["0.2.0"] == "" || st.Installed != nil {
		t.Fatalf("after rollback: %+v", st)
	}
	// the old version does not take the rolled-back one again
	f.u.Version = "0.1.0"
	if _, err := f.u.Check(ctx); err == nil || !strings.Contains(err.Error(), "rolled back") {
		t.Fatalf("bad version offered again: %v", err)
	}
}

func TestHealthyStopsRollback(t *testing.T) {
	f := setup(t, "0.1.0")
	h := newFakeHub(t, f.priv, "0.2.0", map[string][]byte{"kinherd-node-linux-amd64": script("0.2.0")}, nil)
	f.serve(h)
	c, _ := f.u.Check(context.Background())
	if c.Lib != nil {
		t.Fatal("no tflite artifact, yet a library update")
	}
	s, err := f.u.Prepare(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	f.u.Install(s)
	f.u.Version = "0.2.0"
	f.u.Started()
	f.u.Healthy()
	for i := 0; i < MaxStarts+2; i++ {
		if rolled, _ := f.u.Started(); rolled {
			t.Fatal("a healthy version was rolled back")
		}
	}
}

func TestRefusals(t *testing.T) {
	ctx := context.Background()
	t.Run("up to date", func(t *testing.T) {
		f := setup(t, "0.2.0")
		f.serve(newFakeHub(t, f.priv, "0.2.0", map[string][]byte{"kinherd-node-linux-amd64": script("0.2.0")}, nil))
		if _, err := f.u.Check(ctx); !errors.Is(err, ErrUpToDate) {
			t.Fatal(err)
		}
	})
	t.Run("older (downgrade)", func(t *testing.T) {
		f := setup(t, "0.3.0")
		f.serve(newFakeHub(t, f.priv, "0.2.0", map[string][]byte{"kinherd-node-linux-amd64": script("0.2.0")}, nil))
		if _, err := f.u.Check(ctx); !errors.Is(err, ErrUpToDate) {
			t.Fatal(err)
		}
	})
	t.Run("older pre-release (rc.9 on rc.10)", func(t *testing.T) {
		f := setup(t, "0.3.8-rc.10")
		f.serve(newFakeHub(t, f.priv, "0.3.8-rc.9", map[string][]byte{"kinherd-node-linux-amd64": script("0.3.8-rc.9")}, nil))
		if _, err := f.u.Check(ctx); !errors.Is(err, ErrUpToDate) {
			t.Fatal(err)
		}
	})
	t.Run("newer pre-release (rc.10 on rc.9) is offered", func(t *testing.T) {
		f := setup(t, "0.3.8-rc.9")
		f.serve(newFakeHub(t, f.priv, "0.3.8-rc.10", map[string][]byte{"kinherd-node-linux-amd64": script("0.3.8-rc.10")}, nil))
		if c, err := f.u.Check(ctx); err != nil || c.Manifest.Version != "0.3.8-rc.10" {
			t.Fatal(c, err)
		}
	})
	t.Run("untrusted signer", func(t *testing.T) {
		f := setup(t, "0.1.0")
		_, other, _ := ed25519.GenerateKey(rand.Reader)
		f.serve(newFakeHub(t, other, "0.2.0", map[string][]byte{"kinherd-node-linux-amd64": script("0.2.0")}, nil))
		if _, err := f.u.Check(ctx); err == nil || !errors.Is(err, ErrInvalid) {
			t.Fatal(err)
		}
	})
	t.Run("tampered manifest", func(t *testing.T) {
		f := setup(t, "0.1.0")
		h := newFakeHub(t, f.priv, "0.2.0", map[string][]byte{"kinherd-node-linux-amd64": script("0.2.0")}, nil)
		h.manifest.Store([]byte(strings.Replace(string(h.manifest.Load().([]byte)), `"better"`, `"worse"`, 1)))
		f.serve(h)
		if _, err := f.u.Check(ctx); err == nil || !strings.Contains(err.Error(), "signature") {
			t.Fatal(err)
		}
	})
	t.Run("wrong channel", func(t *testing.T) {
		f := setup(t, "0.1.0")
		f.serve(newFakeHub(t, f.priv, "0.2.0", map[string][]byte{"kinherd-node-linux-amd64": script("0.2.0")}, func(d map[string]any) { d["channel"] = "beta" }))
		if _, err := f.u.Check(ctx); err == nil || !strings.Contains(err.Error(), "channel") {
			t.Fatal(err)
		}
	})
	t.Run("no binary for this platform", func(t *testing.T) {
		f := setup(t, "0.1.0")
		f.u.Platform = "linux-arm64"
		f.serve(newFakeHub(t, f.priv, "0.2.0", map[string][]byte{"kinherd-node-linux-amd64": script("0.2.0")}, nil))
		if _, err := f.u.Check(ctx); err == nil || !strings.Contains(err.Error(), "linux-arm64") {
			t.Fatal(err)
		}
	})
	t.Run("minVersion", func(t *testing.T) {
		f := setup(t, "0.1.0")
		f.serve(newFakeHub(t, f.priv, "0.2.0", map[string][]byte{"kinherd-node-linux-amd64": script("0.2.0")}, func(d map[string]any) {
			d["artifacts"].([]any)[0].(map[string]any)["minVersion"] = "0.1.5"
		}))
		if _, err := f.u.Check(ctx); err == nil || !strings.Contains(err.Error(), "reinstall") {
			t.Fatal(err)
		}
	})
	t.Run("tampered artifact", func(t *testing.T) {
		f := setup(t, "0.1.0")
		h := newFakeHub(t, f.priv, "0.2.0", map[string][]byte{"kinherd-node-linux-amd64": script("0.2.0")}, nil)
		f.serve(h)
		c, err := f.u.Check(ctx)
		if err != nil {
			t.Fatal(err)
		}
		h.files["kinherd-node-linux-amd64"] = []byte("#!/bin/sh\necho 0.2.0\n# evil\n")
		if _, err := f.u.Prepare(ctx, c); !errors.Is(err, ErrBroken) {
			t.Fatalf("tampered download: %v", err)
		}
		if b, _ := os.ReadFile(f.u.Exe); string(b) != string(script("0.1.0")) {
			t.Fatal("installed binary touched")
		}
	})
	t.Run("binary reports another version", func(t *testing.T) {
		f := setup(t, "0.1.0")
		f.serve(newFakeHub(t, f.priv, "0.2.0", map[string][]byte{"kinherd-node-linux-amd64": script("0.1.9")}, nil))
		c, _ := f.u.Check(ctx)
		if _, err := f.u.Prepare(ctx, c); !errors.Is(err, ErrBroken) {
			t.Fatalf("version mismatch: %v", err)
		}
	})
	t.Run("failed trial keeps the old binary", func(t *testing.T) {
		f := setup(t, "0.1.0")
		f.serve(newFakeHub(t, f.priv, "0.2.0", map[string][]byte{"kinherd-node-linux-amd64": script("0.2.0")}, nil))
		c, _ := f.u.Check(ctx)
		s, err := f.u.Prepare(ctx, c)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.u.Trial(ctx, s, TrialOptions{Env: []string{"TRIAL_EXIT=3"}, Timeout: 5 * time.Second}); err == nil {
			t.Fatal("failed trial passed")
		}
		f.u.MarkBad("0.2.0", "trial")
		if b, _ := os.ReadFile(f.u.Exe); string(b) != string(script("0.1.0")) {
			t.Fatal("installed binary touched")
		}
		if _, err := f.u.Check(ctx); err == nil || !strings.Contains(err.Error(), "rolled back") {
			t.Fatalf("bad version offered again: %v", err)
		}
	})
}

func TestTrialInterruptedByStop(t *testing.T) {
	ctx := context.Background()
	f := setup(t, "0.1.0")
	f.serve(newFakeHub(t, f.priv, "0.2.0", map[string][]byte{"kinherd-node-linux-amd64": script("0.2.0")}, nil))
	c, err := f.u.Check(ctx)
	if err != nil {
		t.Fatal(err)
	}
	s, err := f.u.Prepare(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	stop, cancel := context.WithCancel(ctx)
	time.AfterFunc(300*time.Millisecond, cancel) // the service is stopped during the trial
	err = f.u.Trial(stop, s, TrialOptions{Env: []string{"TRIAL_SLEEP=5"}, Timeout: 10 * time.Second})
	if !errors.Is(err, ErrTrialInterrupted) {
		t.Fatalf("stopped trial: %v, want ErrTrialInterrupted", err)
	}
	// a trial that fails on its own is not an interruption
	err = f.u.Trial(ctx, s, TrialOptions{Env: []string{"TRIAL_EXIT=3"}, Timeout: 5 * time.Second})
	if err == nil || errors.Is(err, ErrTrialInterrupted) {
		t.Fatalf("failed trial: %v, want a plain failure", err)
	}
	// nothing was marked bad: the version is offered again
	if _, err := f.u.Check(ctx); err != nil {
		t.Fatalf("interrupted version not offered again: %v", err)
	}
}

func TestLoopTrigger(t *testing.T) {
	f := setup(t, "0.1.0")
	f.serve(newFakeHub(t, f.priv, "0.2.0", map[string][]byte{"kinherd-node-linux-amd64": script("0.2.0")}, nil))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	trig := make(chan struct{}, 1)
	got := make(chan *Staged, 1)
	go f.u.Loop(ctx, LoopOptions{First: time.Hour, Every: time.Hour, Auto: false, Trigger: trig}, func(s *Staged) { got <- s })
	trig <- struct{}{}
	select {
	case s := <-got:
		if s.Manifest.Version != "0.2.0" {
			t.Fatal(s.Manifest.Version)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("explicit trigger did not stage the update")
	}
}

func TestCompare(t *testing.T) {
	if Compare("0.10.0", "0.9.0") != 1 || Compare("1.0.0-rc.1", "1.0.0") != -1 || Compare("0.1.0", "0.1.0") != 0 {
		t.Fatal("compare")
	}
}

// A release with signed SHA256SUMS lists SHA256SUMS.sig (kind signature) in its manifest: nodes accept it (they
// rely on the manifest, which covers every file, and ignore kinds they do not install).
func TestManifestWithSumsSignature(t *testing.T) {
	f := setup(t, "0.1.0")
	h := newFakeHub(t, f.priv, "0.2.0", map[string][]byte{"kinherd-node-linux-amd64": script("0.2.0")}, func(doc map[string]any) {
		doc["artifacts"] = append(doc["artifacts"].([]any),
			map[string]any{"name": "SHA256SUMS", "kind": "checksums", "url": "/downloads/node-v0.2.0/SHA256SUMS", "sha256": sum([]byte("s\n")), "size": 2},
			map[string]any{"name": "SHA256SUMS.sig", "kind": "signature", "url": "/downloads/node-v0.2.0/SHA256SUMS.sig", "sha256": sum([]byte("x\n")), "size": 2})
	})
	f.serve(h)
	c, err := f.u.Check(context.Background())
	if err != nil || c.Manifest.Version != "0.2.0" {
		t.Fatalf("check: %v %+v", err, c)
	}
}

// A trial that could not reach the hub at all (exit TrialExitUnreachable) is tried again after 1 h and 4 h and only
// the third such failure marks the version bad; any other failed trial (exit 3, or an unknown code) marks it bad at once.
func TestTrialHubOutageIsRetried(t *testing.T) {
	ctx := context.Background()
	f := setup(t, "0.1.0")
	f.serve(newFakeHub(t, f.priv, "0.2.0", map[string][]byte{"kinherd-node-linux-amd64": script("0.2.0")}, nil))
	now := time.Now()
	f.u.Now = func() time.Time { return now }
	trial := func(exit string) error {
		t.Helper()
		c, err := f.u.Check(ctx)
		if err != nil {
			t.Fatalf("check: %v", err)
		}
		s, err := f.u.Prepare(ctx, c)
		if err != nil {
			t.Fatal(err)
		}
		return f.u.Trial(ctx, s, TrialOptions{Env: []string{"TRIAL_EXIT=" + exit}, Timeout: 5 * time.Second})
	}
	for i, wait := range []time.Duration{time.Hour, 4 * time.Hour} {
		err := trial("4")
		if !errors.Is(err, ErrTrialUnreachable) {
			t.Fatalf("try %d: %v, want ErrTrialUnreachable", i+1, err)
		}
		f.u.TrialFailed("0.2.0", err)
		if _, bad := LoadState(f.u.StateDir).Bad["0.2.0"]; bad {
			t.Fatalf("try %d: marked bad after a hub outage", i+1)
		}
		now = now.Add(wait - time.Minute)
		if _, err := f.u.Check(ctx); err == nil || !strings.Contains(err.Error(), "trying again after") {
			t.Fatalf("try %d: offered again before the wait: %v", i+1, err)
		}
		now = now.Add(2 * time.Minute)
	}
	err := trial("4")
	f.u.TrialFailed("0.2.0", err)
	if why, bad := LoadState(f.u.StateDir).Bad["0.2.0"]; !bad || !strings.Contains(why, "3 trials could not reach the hub") {
		t.Fatalf("third unreachable trial: bad %q %v", why, bad)
	}
	for _, exit := range []string{"3", "5"} {
		g := setup(t, "0.1.0")
		g.serve(newFakeHub(t, g.priv, "0.2.0", map[string][]byte{"kinherd-node-linux-amd64": script("0.2.0")}, nil))
		c, _ := g.u.Check(ctx)
		s, err := g.u.Prepare(ctx, c)
		if err != nil {
			t.Fatal(err)
		}
		err = g.u.Trial(ctx, s, TrialOptions{Env: []string{"TRIAL_EXIT=" + exit}, Timeout: 5 * time.Second})
		if err == nil || errors.Is(err, ErrTrialUnreachable) {
			t.Fatalf("exit %s: %v, want a plain failure", exit, err)
		}
		g.u.TrialFailed("0.2.0", err)
		if _, bad := LoadState(g.u.StateDir).Bad["0.2.0"]; !bad {
			t.Fatalf("exit %s: not marked bad at once", exit)
		}
	}
}
