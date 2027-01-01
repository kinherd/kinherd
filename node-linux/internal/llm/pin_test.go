// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func writeFile(t *testing.T, path, body string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func digest(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

// pinFixture is a model, an mmproj, a "binary" with two libraries in bin/ and lib/, and a pin file.
func pinFixture(t *testing.T) (Config, string, string) {
	d := tempDir(t)
	for _, sub := range []string{"bin", "lib", "state"} {
		if err := os.Mkdir(filepath.Join(d, sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(d, "bin", "libggml-cpu.so"), "cpu backend")
	writeFile(t, filepath.Join(d, "lib", "libllama.dylib"), "llama lib")
	writeFile(t, filepath.Join(d, "lib", "libunrelated.so"), "not pinned from lib/")
	c := Config{ID: "m", Model: writeFile(t, filepath.Join(d, "m.gguf"), "weights"),
		MMProj: writeFile(t, filepath.Join(d, "p.gguf"), "projector")}
	return c, writeFile(t, filepath.Join(d, "bin", "llama-server"), "binary"), filepath.Join(d, "state", PinFileName)
}

func libsOf() map[string]string {
	return map[string]string{"libggml-cpu.so": digest("cpu backend"), "libllama.dylib": digest("llama lib")}
}

func isRefused(err error) bool { var re *RefusedError; return errors.As(err, &re) }

func resetHashed() { pinMu.Lock(); hashedHere = map[string]stamp{}; pinMu.Unlock() }

// Digests in config.json are checked for the model, the mmproj, the binary and its libraries.
func TestVerifyConfigDigests(t *testing.T) {
	c, bin, pf := pinFixture(t)
	c.SHA256, c.MMProjSHA256, c.BinarySHA256, c.LibrarySHA256 = Hashes{digest("weights")}, digest("projector"), digest("binary"), libsOf()
	p, _, _, err := Verify(c, bin, pf, quiet())
	if err != nil || p.Binary != digest("binary") || p.MMProj != digest("projector") || len(p.Model) != 1 || len(p.Libraries) != 2 ||
		c.PinSource(pf) != PinConfig {
		t.Fatalf("%+v %v", p, err)
	}
	for name, f := range map[string]func(*Config){
		"model":  func(c *Config) { c.SHA256 = Hashes{digest("other")} },
		"mmproj": func(c *Config) { c.MMProjSHA256 = digest("other") },
		"binary": func(c *Config) { c.BinarySHA256 = digest("other") },
		"library": func(c *Config) {
			c.LibrarySHA256 = map[string]string{"libggml-cpu.so": digest("x"), "libllama.dylib": digest("llama lib")}
		},
		"missing": func(c *Config) { c.LibrarySHA256 = map[string]string{"libggml-cpu.so": digest("cpu backend")} },
		"gone":    func(c *Config) { c.LibrarySHA256["libggml-metal.so"] = digest("y") },
	} {
		cc := c
		cc.LibrarySHA256 = libsOf()
		f(&cc)
		if _, _, _, err := Verify(cc, bin, pf, quiet()); !isRefused(err) {
			t.Errorf("%s: accepted: %v", name, err)
		}
		if _, _, _, err := Verify(cc, bin, "", quiet()); !isRefused(err) {
			t.Errorf("%s: accepted without a pin file: %v", name, err)
		}
	}
	c.SHA256 = Hashes{digest("weights"), digest("x")}
	if _, _, _, err := Verify(c, bin, pf, quiet()); !isRefused(err) {
		t.Fatalf("two digests for one file: %v", err)
	}
	if err := (Config{ID: "x", Model: "/m.gguf", SHA256: Hashes{digest("a"), digest("b")}}).Check(); err == nil {
		t.Fatal("Check: two digests for one file")
	}
}

// A config.json digest is checked by reading the file at least once per process: a pin file entry that claims
// the digest for the file's current stamp is not trusted.
func TestVerifyConfigDigestHashedOncePerProcess(t *testing.T) {
	c, bin, pf := pinFixture(t)
	if _, _, _, err := Verify(c, bin, pf, quiet()); err != nil { // first-use entries with the current stamps
		t.Fatal(err)
	}
	writeFile(t, c.Model, "swapped")
	if _, err := os.Stat(c.Model); err != nil {
		t.Fatal(err)
	}
	doc, _ := readPins(pf)
	e := doc["m"]["model"]
	fi, _ := os.Stat(c.Model)
	e.stamp, _ = stampOf(fi)
	e.SHA256 = digest("weights") // forged: the old digest for the new file
	doc["m"]["model"] = e
	if err := writePins(pf, doc); err != nil {
		t.Fatal(err)
	}
	resetHashed()
	c.SHA256 = Hashes{digest("weights")}
	if _, _, _, err := Verify(c, bin, pf, quiet()); !isRefused(err) {
		t.Fatalf("forged cache entry trusted: %v", err)
	}
}

// Without digests the files are pinned on first use in the pin file, and a later change is refused: a changed
// file, a new library next to the binary, a swap that keeps size and modification time.
func TestVerifyTrustOnFirstUse(t *testing.T) {
	c, bin, pf := pinFixture(t)
	p, _, _, err := Verify(c, bin, pf, quiet())
	if err != nil || c.PinSource(pf) != PinFirstUse || p.Model[0] != digest("weights") || p.Libraries["libllama.dylib"] != digest("llama lib") ||
		p.Libraries["libunrelated.so"] != "" {
		t.Fatalf("%+v %v", p, err)
	}
	if st, _ := os.Stat(pf); st.Mode().Perm() != 0o600 {
		t.Errorf("pin file mode %v", st.Mode())
	}
	if sp, err := StoredPins(c, pf); err != nil || sp.Binary != digest("binary") || sp.Model[0] != digest("weights") || sp.MMProj != digest("projector") || len(sp.Libraries) != 2 {
		t.Fatalf("stored pins %+v %v", sp, err)
	}
	if _, _, _, err := Verify(c, bin, pf, quiet()); err != nil {
		t.Fatalf("second start: %v", err)
	}
	lib := filepath.Join(filepath.Dir(bin), "libggml-cpu.so")
	for _, f := range []string{c.Model, c.MMProj, bin, lib} {
		old, _ := os.ReadFile(f)
		st, _ := os.Stat(f)
		writeFile(t, f, strings.Repeat("x", len(old))) // same size
		_ = os.Chtimes(f, st.ModTime(), st.ModTime())  // same modification time
		if _, _, _, err := Verify(c, bin, pf, quiet()); !isRefused(err) || !strings.Contains(err.Error(), "pinned on first use") {
			t.Errorf("%s swapped: %v", f, err)
		}
		writeFile(t, f, string(old)) // the same content again is fine
		if _, _, _, err := Verify(c, bin, pf, quiet()); err != nil {
			t.Errorf("%s restored: %v", f, err)
		}
	}
	plugin := writeFile(t, filepath.Join(filepath.Dir(bin), "libggml-evil.so"), "evil")
	if _, _, _, err := Verify(c, bin, pf, quiet()); !isRefused(err) || !strings.Contains(err.Error(), "appeared") {
		t.Fatalf("new library: %v", err)
	}
	// pin --reset: the files as they are now become the pin
	if p, err := PinNow(c, bin, pf); err != nil || p.Libraries["libggml-evil.so"] != digest("evil") {
		t.Fatalf("reset: %+v %v", p, err)
	}
	if _, _, _, err := Verify(c, bin, pf, quiet()); err != nil {
		t.Fatalf("after reset: %v", err)
	}
	os.Remove(plugin)
	// a digest in config.json overrides the first-use pin
	writeFile(t, c.Model, "new weights")
	c.SHA256 = Hashes{digest("new weights")}
	if _, _, _, err := Verify(c, bin, pf, quiet()); err != nil {
		t.Fatalf("config digest after first use: %v", err)
	}
	if err := ForgetPins("m", pf); err != nil {
		t.Fatal(err)
	}
	if sp, _ := StoredPins(c, pf); sp.Binary != "" {
		t.Fatalf("forgotten pins: %+v", sp)
	}
	// no pin file: nothing to keep a first-use pin in
	if (Config{ID: "m", Model: c.Model}).PinSource("") != PinNone {
		t.Fatal("source without a pin file")
	}
	if _, _, _, err := Verify(Config{ID: "m", Model: c.Model}, bin, "", quiet()); err != nil {
		t.Fatalf("no pin file: %v", err)
	}
}

// An unchanged file is not hashed again after a restart: the first-use entry is trusted while size, times,
// device and inode match.
func TestVerifyCache(t *testing.T) {
	c, bin, pf := pinFixture(t)
	if _, _, _, err := Verify(c, bin, pf, quiet()); err != nil {
		t.Fatal(err)
	}
	doc, _ := readPins(pf)
	e := doc["m"]["model"]
	e.SHA256 = digest("cached") // a cache hit returns the stored digest without reading the file
	doc["m"]["model"] = e
	if err := writePins(pf, doc); err != nil {
		t.Fatal(err)
	}
	if p, _, _, err := Verify(c, bin, pf, quiet()); err != nil || p.Model[0] != digest("cached") {
		t.Fatalf("hashed again: %+v %v", p, err)
	}
	e.Ino++ // another inode: hashed again, and the real digest no longer matches the (now wrong) pin
	doc["m"]["model"] = e
	_ = writePins(pf, doc)
	if _, _, _, err := Verify(c, bin, pf, quiet()); !isRefused(err) {
		t.Fatalf("other inode trusted: %v", err)
	}
}

// Files and directories another user or everyone could change are refused; a group-writable one is a warning.
// A pin file in a directory others may write is refused.
func TestVerifyPermissions(t *testing.T) {
	c, bin, pf := pinFixture(t)
	if err := os.Chmod(c.Model, 0o620); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := Verify(c, bin, pf, quiet()); !isRefused(err) || !strings.Contains(err.Error(), "first use") {
		t.Fatalf("group-writable model pinned on first use: %v", err)
	}
	cd := c // with config.json digests group-write is a warning
	cd.SHA256, cd.MMProjSHA256, cd.BinarySHA256, cd.LibrarySHA256 = Hashes{digest("weights")}, digest("projector"), digest("binary"), libsOf()
	if _, _, warns, err := Verify(cd, bin, pf, quiet()); err != nil || len(warns) != 1 || !strings.Contains(warns[0], "group") {
		t.Fatalf("group-writable model with a digest: %v %v", warns, err)
	}
	if err := os.Chmod(c.Model, 0o602); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := Verify(c, bin, pf, quiet()); !isRefused(err) || !strings.Contains(err.Error(), "others") {
		t.Fatalf("world-writable model: %v", err)
	}
	_ = os.Chmod(c.Model, 0o600)
	dir := filepath.Dir(bin)
	if err := os.Chmod(dir, 0o707); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := Verify(c, bin, pf, quiet()); !isRefused(err) || !strings.Contains(err.Error(), "others") {
		t.Fatalf("world-writable binary directory: %v", err)
	}
	_ = os.Chmod(dir, 0o1777) // sticky, but this user's: still refused (only root's sticky directories are exempt)
	if _, _, _, err := Verify(c, bin, pf, quiet()); !isRefused(err) {
		t.Fatalf("own sticky world-writable directory: %v", err)
	}
	_ = os.Chmod(dir, 0o770) // a group-writable plugin directory: refused for first-use pins, a warning (once) with digests
	_ = ForgetPins("m", pf)  // nothing pinned yet
	if _, _, _, err := Verify(c, bin, pf, quiet()); !isRefused(err) {
		t.Fatalf("own group-writable directory, first use: %v", err)
	}
	if _, _, warns, err := Verify(cd, bin, pf, quiet()); err != nil || len(warns) != 1 {
		t.Fatalf("own group-writable directory with digests: %v %v", warns, err)
	}
	_ = os.Chmod(dir, 0o700)
	// a symlink in a directory others may write: the directory of the unresolved path counts too
	open := filepath.Join(tempDir(t), "open")
	if err := os.Mkdir(open, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(open, "m.gguf")
	if err := os.Symlink(c.Model, link); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(open, 0o707)
	cl := c
	cl.Model = link
	if _, _, _, err := Verify(cl, bin, pf, quiet()); !isRefused(err) || !strings.Contains(err.Error(), open) {
		t.Fatalf("symlink in a world-writable directory: %v", err)
	}
	_ = os.Chmod(open, 0o700)
	if err := os.Chmod(filepath.Dir(pf), 0o770); err != nil {
		t.Fatal(err)
	}
	if err := writePins(pf, pinDoc{}); err == nil {
		t.Fatal("pin file written into a group-writable directory")
	}
	_ = os.Chmod(filepath.Dir(pf), 0o700)
	plink := filepath.Join(filepath.Dir(pf), "link.json")
	if err := os.Symlink(c.Model, plink); err != nil {
		t.Fatal(err)
	}
	if _, err := readPins(plink); err == nil {
		t.Fatal("symlinked pin file read")
	}
}

// A root-owned sticky directory that everyone may write (/tmp) does not make the files below it unsafe.
func TestPermsUnderTmp(t *testing.T) {
	fi, err := os.Stat("/tmp/")
	if err != nil || fi.Mode()&os.ModeSticky == 0 || fi.Mode().Perm()&0o002 == 0 || idOf(fi).UID != 0 {
		t.Skip("no root-owned sticky /tmp here")
	}
	d, err := os.MkdirTemp("/tmp", "pin-test-")
	if err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	f := writeFile(t, filepath.Join(d, "m.gguf"), "weights")
	real, _ := filepath.EvalSymlinks(f)
	if warns, err := checkPerms("model", f, real, "strict"); err != nil || len(warns) != 0 {
		t.Fatalf("%v %v", warns, err)
	}
}

func TestChanged(t *testing.T) {
	c, bin, pf := pinFixture(t)
	_, ws, _, err := Verify(c, bin, pf, quiet())
	if err != nil || Changed(ws) != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	writeFile(t, c.MMProj, "projector") // rewritten, same content and size: the file was touched
	if err := Changed(ws); !isRefused(err) || !strings.Contains(err.Error(), "mmproj") {
		t.Fatalf("%v", err)
	}
}

func TestPinNowAndShards(t *testing.T) {
	d := tempDir(t)
	first := writeFile(t, filepath.Join(d, "big-00001-of-00002.gguf"), "a")
	writeFile(t, filepath.Join(d, "big-00002-of-00002.gguf"), "b")
	if fs := ModelFiles(first); len(fs) != 2 || !strings.HasSuffix(fs[1], "big-00002-of-00002.gguf") {
		t.Fatalf("shards %v", fs)
	}
	if fs := ModelFiles(filepath.Join(d, "big-00002-of-00002.gguf")); len(fs) != 1 {
		t.Fatalf("not the first shard: %v", fs)
	}
	bin := writeFile(t, filepath.Join(d, "llama-server"), "binary")
	pf := filepath.Join(d, PinFileName)
	p, err := PinNow(Config{ID: "big", Model: first}, bin, pf)
	if err != nil || len(p.Model) != 2 || p.Model[0] != digest("a") || p.Model[1] != digest("b") || p.Binary != digest("binary") {
		t.Fatalf("%+v %v", p, err)
	}
	if sp, _ := StoredPins(Config{ID: "big", Model: first}, pf); len(sp.Model) != 2 || sp.Model[1] != digest("b") {
		t.Fatalf("stored shards %+v", sp)
	}
	c := Config{ID: "big", Model: first, SHA256: p.Model, BinarySHA256: p.Binary}
	if _, _, _, err := Verify(c, bin, pf, quiet()); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(d, "big-00002-of-00002.gguf"), "B")
	if _, _, _, err := Verify(c, bin, pf, quiet()); !isRefused(err) || !strings.Contains(err.Error(), "shard 2/2") {
		t.Fatalf("swapped shard: %v", err)
	}
	// JSON: one digest is a string, several a list; both read back
	b, _ := json.Marshal(Config{ID: "x", SHA256: Hashes{digest("a")}})
	if !strings.Contains(string(b), `"sha256":"`+digest("a")+`"`) {
		t.Fatalf("%s", b)
	}
	var back Config
	if err := json.Unmarshal([]byte(`{"id":"x","sha256":["`+digest("a")+`","`+digest("b")+`"]}`), &back); err != nil || len(back.SHA256) != 2 {
		t.Fatalf("%+v %v", back, err)
	}
	if err := (Config{ID: "x", Model: "/m", SHA256: Hashes{"ABC"}}).Check(); err == nil {
		t.Fatal("bad digest accepted")
	}
}

// fastRecheck makes the running checks repeat every 20 ms.
func fastRecheck(s *Server) { s.PinRecheck = 20 * time.Millisecond }

// startFake starts a Server for c with the fake llama-server; opts set its fields before Run starts (no race).
func startFake(t *testing.T, c Config, pf string, opts ...func(*Server)) (*Server, context.CancelFunc) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c.Binary = exe
	s := New(c, quiet())
	s.OtherOwner = ownJobs // the tests' requests are the owner's
	s.PinFile = pf
	s.LoadPoll, s.MaxBackoff = 10*time.Millisecond, 10*time.Millisecond
	for _, o := range opts {
		o(s)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.SetActive(true)
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx) }()
	// stop waits for Run to return, so the next test may swap the package's test hooks without a race
	stop := func() {
		cancel()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Errorf("llm server did not stop")
		}
	}
	return s, stop
}

// The server refuses to start llama-server for a swapped file, says so in its status and does not retry.
func TestServerRefusesSwappedModel(t *testing.T) {
	d := tempDir(t)
	model := writeFile(t, filepath.Join(d, "m.gguf"), "weights")
	s, cancel := startFake(t, Config{ID: "m", Model: model, SHA256: Hashes{digest("other")}}, filepath.Join(d, "state", PinFileName))
	defer cancel()
	waitState(t, s, StateError)
	time.Sleep(50 * time.Millisecond)
	st := s.Status()
	if st.PID != 0 || st.Restarts != 0 || !strings.Contains(st.Error, "sha256 mismatch") || st.Pin != PinFirstUse || st.Pins != nil {
		t.Fatalf("%+v", st)
	}
}

// llama-server gets an allowlisted environment, an empty config directory, --no-webui and an API key the node
// sends; a system llama.cpp config file stops the start; a pinned file changed while it runs stops it.
func TestServerSurface(t *testing.T) {
	d := tempDir(t)
	model := writeFile(t, filepath.Join(d, "m.gguf"), "weights")
	pf := filepath.Join(d, "state", PinFileName)
	t.Setenv("LLAMA_ARG_HF_REPO", "org/repo")
	t.Setenv("LLAMA_ARG_CACHE_RAM", "9999")
	t.Setenv("DYLD_INSERT_LIBRARIES", "/x.dylib")
	t.Setenv("LD_PRELOAD", "/x.so")
	t.Setenv("GGML_BACKEND_PATH", "/x.so")
	t.Setenv("CUDA_VISIBLE_DEVICES", "1")
	s, cancel := startFake(t, Config{ID: "m", Model: model}, pf, fastRecheck)
	defer cancel()
	waitState(t, s, StateLoaded)
	st := s.Status()
	res, err := fakeGet(s, "/env")
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Env, Args []string
		Dir       string
	}
	_ = json.NewDecoder(res.Body).Decode(&got)
	res.Body.Close()
	env := strings.Join(got.Env, "\n")
	for _, bad := range []string{"LLAMA_ARG_HF_REPO", "LLAMA_ARG_CACHE_RAM=9999", "DYLD_", "LD_PRELOAD", "GGML_BACKEND_PATH"} {
		if strings.Contains(env, bad) {
			t.Errorf("%s reached llama-server", bad)
		}
	}
	cfg := ""
	for _, e := range got.Env {
		if v, ok := strings.CutPrefix(e, "XDG_CONFIG_HOME="); ok {
			cfg = v
		}
	}
	rd, _ := filepath.EvalSymlinks(d) // the node gives llama-server real paths (macOS: /var is /private/var)
	if ents, err := os.ReadDir(cfg); err != nil || len(ents) != 0 || !strings.HasPrefix(cfg, filepath.Join(rd, "state")) {
		t.Errorf("config dir %q %v %v", cfg, ents, err)
	}
	for _, want := range []string{"VK_LOADER_LAYERS_DISABLE=~implicit~", "XDG_DATA_DIRS=/usr/share",
		"XDG_DATA_HOME=" + filepath.Join(rd, "state", "llama-data"), "CUDA_CACHE_DISABLE=1", "LLAMA_ARG_CACHE_RAM=1024"} {
		if !strings.Contains(env, want) {
			t.Errorf("no %s", want)
		}
	}
	if real, _ := filepath.EvalSymlinks(os.Args[0]); got.Dir != filepath.Dir(real) && !strings.HasSuffix(real, got.Dir) {
		t.Errorf("working directory %s", got.Dir)
	}
	if !strings.Contains(env, "CUDA_VISIBLE_DEVICES=1") || !strings.Contains(env, "LLAMA_API_KEY=") || !slices.Contains(got.Args, "--no-webui") {
		t.Errorf("env %s args %v", env, got.Args)
	}
	if a := s.Chat(context.Background(), []byte(`{"messages":[{"role":"user","content":"hi"}]}`), 4, nil); a.Status != 200 {
		t.Fatalf("chat with the API key: %d %s", a.Status, a.Body)
	}
	if r, _ := fakeClient(s).Post(fakeBase(st.URL)+"/v1/chat/completions", "application/json", strings.NewReader(`{}`)); r == nil || r.StatusCode != 401 {
		t.Fatal("llama-server answered without the API key")
	}
	if b, err := os.ReadFile(KeyFile(filepath.Join(d, "state"), "m")); err != nil || !strings.Contains(env, "LLAMA_API_KEY="+strings.TrimSpace(string(b))) {
		t.Fatalf("key file %q %v", b, err)
	}
	time.Sleep(5 * time.Millisecond)
	writeFile(t, model, "weights") // touched while running
	waitState(t, s, StateError)
	if st := s.Status(); !strings.Contains(st.Error, "changed while llama-server ran") || st.PID != 0 {
		t.Fatalf("%+v", st)
	}
	cancel()

	ini := writeFile(t, filepath.Join(d, "config.ini"), "[*]\nhf-repo = org/repo\n")
	old := systemConfigINI
	systemConfigINI = ini
	defer func() { systemConfigINI = old }()
	s2, cancel2 := startFake(t, Config{ID: "m2", Model: model}, pf)
	defer cancel2()
	waitState(t, s2, StateError)
	if st := s2.Status(); !strings.Contains(st.Error, ini) {
		t.Fatalf("%+v", st)
	}
}

func TestChildEnv(t *testing.T) {
	got := childEnv([]string{"PATH=/bin", "LLAMA_ARG_HF_REPO=x/y", "LLAMA_API_KEY=k", "HF_TOKEN=t", "HOME=/h", "LC_ALL=C",
		"LD_LIBRARY_PATH=/x", "DYLD_LIBRARY_PATH=/x", "GGML_VK_VISIBLE_DEVICES=0", "GGML_BACKEND_PATH=/x", "XDG_CONFIG_HOME=/c"})
	if strings.Join(got, " ") != "PATH=/bin HOME=/h LC_ALL=C GGML_VK_VISIBLE_DEVICES=0" {
		t.Fatalf("%v", got)
	}
}

// Starting with symlinks: llama-server gets the resolved binary, model and mmproj; a symlink that is pointed at
// another file (even with the same content) while it runs stops it; the key file goes away when it stops; without
// a state directory the temporary directories go away too.
func TestServerSymlinksAndCleanup(t *testing.T) {
	d := tempDir(t)
	real := writeFile(t, filepath.Join(d, "real.gguf"), "weights")
	link := filepath.Join(d, "m.gguf")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	pf := filepath.Join(d, "state", PinFileName)
	s, cancel := startFake(t, Config{ID: "m", Model: link}, pf, fastRecheck)
	defer cancel()
	waitState(t, s, StateLoaded)
	res, err := fakeGet(s, "/env")
	if err != nil {
		t.Fatal(err)
	}
	var got struct{ Args []string }
	_ = json.NewDecoder(res.Body).Decode(&got)
	res.Body.Close()
	realModel, _ := filepath.EvalSymlinks(real)
	if i := slices.Index(got.Args, "--model"); i < 0 || got.Args[i+1] != realModel {
		t.Fatalf("args %v", got.Args)
	}
	if _, err := os.Stat(KeyFile(filepath.Join(d, "state"), "m")); err != nil {
		t.Fatal(err)
	}
	other := writeFile(t, filepath.Join(d, "other.gguf"), "weights")
	_ = os.Remove(link)
	if err := os.Symlink(other, link); err != nil {
		t.Fatal(err)
	}
	waitState(t, s, StateError)
	if st := s.Status(); !strings.Contains(st.Error, "resolves to another file") {
		t.Fatalf("%+v", st)
	}
	if _, err := os.Stat(KeyFile(filepath.Join(d, "state"), "m")); !os.IsNotExist(err) {
		t.Fatalf("key file left behind: %v", err)
	}
	cancel()

	s2, cancel2 := startFake(t, Config{ID: "m2", Model: real}, "")
	defer cancel2()
	waitState(t, s2, StateLoaded)
	res, err = fakeGet(s2, "/env")
	if err != nil {
		t.Fatal(err)
	}
	var env struct{ Env []string }
	_ = json.NewDecoder(res.Body).Decode(&env)
	res.Body.Close()
	tmp := ""
	for _, e := range env.Env {
		if v, ok := strings.CutPrefix(e, "XDG_CONFIG_HOME="); ok {
			tmp = filepath.Dir(v)
		}
	}
	if _, err := os.Stat(tmp); err != nil {
		t.Fatalf("temp dir %q: %v", tmp, err)
	}
	s2.SetActive(false)
	waitState(t, s2, StateUnloaded)
	for i := 0; i < 100; i++ {
		if _, err := os.Stat(tmp); os.IsNotExist(err) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("temp dir %s left behind", tmp)
}

// The shards of a split model must resolve to one directory with their shard names.
func TestShardsResolveTogether(t *testing.T) {
	d, e := tempDir(t), tempDir(t)
	first := writeFile(t, filepath.Join(d, "big-00001-of-00002.gguf"), "a")
	writeFile(t, filepath.Join(e, "big-00002-of-00002.gguf"), "b")
	if err := os.Symlink(filepath.Join(e, "big-00002-of-00002.gguf"), filepath.Join(d, "big-00002-of-00002.gguf")); err != nil {
		t.Fatal(err)
	}
	bin := writeFile(t, filepath.Join(d, "llama-server"), "binary")
	if _, _, _, err := Verify(Config{ID: "big", Model: first}, bin, "", quiet()); !isRefused(err) || !strings.Contains(err.Error(), "one directory") {
		t.Fatalf("%v", err)
	}
}

// A $PATH change that makes "llama-server" another file is refused, not pinned again.
func TestBinaryOnPathChanged(t *testing.T) {
	c, bin, pf := pinFixture(t)
	if _, _, _, err := Verify(c, bin, pf, quiet()); err != nil {
		t.Fatal(err)
	}
	other := tempDir(t)
	bin2 := writeFile(t, filepath.Join(other, "llama-server"), "binary")
	if _, _, _, err := Verify(c, bin2, pf, quiet()); !isRefused(err) || !strings.Contains(err.Error(), "pin --reset") {
		t.Fatalf("%v", err)
	}
	c.Binary = bin2 // config.json names it: pinned anew
	if _, _, _, err := Verify(c, bin2, pf, quiet()); err != nil {
		t.Fatal(err)
	}
}

// What is pinned besides the binary's directory: llama.cpp's libraries in ../lib, Homebrew's ggml keg, a backend
// directory named in libggml, Metal libraries and kernels.
func TestRuntimeFiles(t *testing.T) {
	root := tempDir(t)
	bin := filepath.Join(root, "Cellar", "llama.cpp", "1", "bin")
	plug := filepath.Join(root, "ggml-plugins")
	for _, dir := range []string{bin, filepath.Join(bin, "kernels"), filepath.Join(root, "Cellar", "llama.cpp", "1", "lib"),
		filepath.Join(root, "opt", "ggml", "libexec"), plug} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	exe := writeFile(t, filepath.Join(bin, "llama-server"), "binary")
	writeFile(t, filepath.Join(bin, "default.metallib"), "metal")
	writeFile(t, filepath.Join(bin, "kernels", "ggml-metal.metal"), "kernel")
	writeFile(t, filepath.Join(bin, "notes.txt"), "not pinned")
	writeFile(t, filepath.Join(root, "Cellar", "llama.cpp", "1", "lib", "libggml-base.so"), "base\x00"+plug+"\x00rest")
	writeFile(t, filepath.Join(root, "Cellar", "llama.cpp", "1", "lib", "libcurl.so"), "not llama.cpp's")
	writeFile(t, filepath.Join(root, "opt", "ggml", "libexec", "libggml-cpu-haswell.so"), "keg")
	writeFile(t, filepath.Join(plug, "libggml-cuda.so"), "cuda")
	fs, _, err := runtimeFiles(exe)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range fs {
		names = append(names, filepath.Base(f))
	}
	slices.Sort(names)
	if got := strings.Join(names, " "); got != "default.metallib ggml-metal.metal libggml-base.so libggml-cpu-haswell.so libggml-cuda.so" {
		t.Fatalf("pinned %s", got)
	}
	// a name twice is refused
	writeFile(t, filepath.Join(plug, "libggml-cpu-haswell.so"), "again")
	if _, _, err := runtimeFiles(exe); !isRefused(err) {
		t.Fatalf("duplicate: %v", err)
	}
}

// Dependencies are read from the binary's own format; rpath and loader path forms are resolved.
func TestDynDeps(t *testing.T) {
	exe, _ := os.Executable()
	needed, _, kind := dynDeps(exe)
	if runtime.GOOS == "darwin" && (kind != "macho" || !slices.ContainsFunc(needed, func(n string) bool { return strings.Contains(n, "libSystem") })) {
		t.Fatalf("%s %v", kind, needed)
	}
	if runtime.GOOS == "linux" && kind != "elf" {
		t.Fatalf("%s", kind)
	}
	d := tempDir(t)
	lib := writeFile(t, filepath.Join(d, "libllama.dylib"), "x")
	if got := resolveDep("@rpath/libllama.dylib", exe, filepath.Join(d, "llama-server"), []string{"/nope", "@executable_path"}, "macho"); got != lib {
		t.Fatalf("@rpath: %q", got)
	}
	if got := resolveDep("@loader_path/libllama.dylib", filepath.Join(d, "libggml.dylib"), exe, nil, "macho"); got != lib {
		t.Fatalf("@loader_path: %q", got)
	}
	so := writeFile(t, filepath.Join(d, "libllama.so"), "x")
	if got := resolveDep("libllama.so", exe, exe, []string{d}, "elf"); got != so {
		t.Fatalf("runpath: %q", got)
	}
	conf := writeFile(t, filepath.Join(d, "ld.so.conf"), "include conf.d/*.conf\n/opt/a # comment\n")
	_ = os.Mkdir(filepath.Join(d, "conf.d"), 0o700)
	writeFile(t, filepath.Join(d, "conf.d", "x.conf"), "/opt/b\n")
	if got := strings.Join(ldSoConf(conf, 0), " "); got != "/opt/b /opt/a" {
		t.Fatalf("ld.so.conf: %q", got)
	}
}

// A llama-server that mapped one of llama.cpp's libraries that is not pinned, a deleted one, or (Linux) a pinned
// path with another device and inode is stopped.
func TestCheckMapped(t *testing.T) {
	old := mappedFiles
	defer func() { mappedFiles = old }()
	ctx := context.Background()
	ws := []Watch{{Role: "library libggml.so", Path: "/pinned/libggml.so", st: stamp{Dev: 5, Ino: 7}, ok: true}}
	set := func(ms ...mapping) { mappedFiles = func(context.Context, int) ([]mapping, error) { return ms, nil } }
	set(mapping{Path: "/usr/lib/libc.so.6"}, mapping{Path: "/pinned/libggml.so", Dev: 5, Ino: 7, HasID: true})
	if err := checkMapped(ctx, 1, ws); err != nil {
		t.Fatal(err)
	}
	set(mapping{Path: "/pinned/libggml.so", Dev: 46, Ino: 7, HasID: true}) // btrfs / overlayfs: another device number
	if err := checkMapped(ctx, 1, ws); err != nil {
		t.Fatalf("same inode on another device number: %v", err)
	}
	for name, m := range map[string]mapping{
		"not pinned": {Path: "/elsewhere/libggml-evil.so"},
		"deleted":    {Path: "/pinned/libggml.so", Deleted: true},
		"inode":      {Path: "/pinned/libggml.so", Dev: 5, Ino: 8, HasID: true},
	} {
		set(m)
		if err := checkMapped(ctx, 1, ws); !isRefused(err) {
			t.Errorf("%s: %v", name, err)
		}
	}
	mappedFiles = func(context.Context, int) ([]mapping, error) { return nil, errNoMaps }
	if err := checkMapped(ctx, 1, ws); err == nil || isRefused(err) {
		t.Fatalf("listing error: %v", err)
	}
	if runtime.GOOS == "linux" || runtime.GOOS == "darwin" { // the real listing of this process
		fs, err := systemMappedFiles(ctx, os.Getpid())
		if err != nil || len(fs) == 0 {
			t.Fatalf("mapped files of this process: %v (%v)", fs, err)
		}
	}
}

func TestParseProcMaps(t *testing.T) {
	ms := parseProcMaps("7f00-7f10 r-xp 00000000 fd:01 1234 /usr/lib/libggml.so (deleted)\n" +
		"7f10-7f20 r--p 00000000 103:02 99      /opt/my  dir/libllama.so\n7f20-7f30 rw-p 00000000 00:00 0 \n7f30-7f40 r--p 0 00:00 0 [heap]\n")
	if len(ms) != 2 || ms[0].Path != "/usr/lib/libggml.so" || !ms[0].Deleted || ms[0].Ino != 1234 || ms[0].Dev != int64(mkdev(0xfd, 1)) ||
		ms[1].Path != "/opt/my  dir/libllama.so" || ms[1].Deleted || ms[1].Dev != int64(mkdev(0x103, 2)) {
		t.Fatalf("%+v", ms)
	}
	if mkdev(8, 1) != 0x801 || mkdev(259, 2) != 0x10302 {
		t.Fatalf("mkdev %x %x", mkdev(8, 1), mkdev(259, 2))
	}
}

// The first running check must succeed before the model counts as loaded; a later one that cannot list the
// mapped files is a warning in the status every time.
func TestServerMappedCheckFailClosed(t *testing.T) {
	old := mappedFiles
	defer func() { mappedFiles = old }()
	var calls atomic.Int32
	mappedFiles = func(context.Context, int) ([]mapping, error) { calls.Add(1); return nil, errNoMaps }
	d := tempDir(t)
	model := writeFile(t, filepath.Join(d, "m.gguf"), "weights")
	s, cancel := startFake(t, Config{ID: "m", Model: model}, filepath.Join(d, "state", PinFileName))
	waitState(t, s, StateError)
	if st := s.Status(); !strings.Contains(st.Error, "cannot check the files") || st.PID != 0 {
		t.Fatalf("%+v", st)
	}
	cancel()

	mappedFiles = func(context.Context, int) ([]mapping, error) {
		if calls.Add(1) > 2 {
			return nil, errNoMaps
		}
		return nil, nil
	}
	s2, cancel2 := startFake(t, Config{ID: "m2", Model: model}, filepath.Join(d, "state", PinFileName), fastRecheck)
	defer cancel2()
	waitState(t, s2, StateLoaded)
	for i := 0; i < 300 && len(s2.Status().Warnings) < 2; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if st := s2.Status(); st.State != StateLoaded || len(st.Warnings) < 2 || !strings.Contains(st.Warnings[0], "cannot check") {
		t.Fatalf("%+v", st)
	}
}

// A new library or plugin in a scanned directory after the check is a change.
func TestChangedPluginDirectory(t *testing.T) {
	c, bin, pf := pinFixture(t)
	_, ws, _, err := Verify(c, bin, pf, quiet())
	if err != nil || Changed(ws) != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(filepath.Dir(bin), "notes.txt"), "not loaded") // not a library: no change
	writeFile(t, filepath.Join(filepath.Dir(filepath.Dir(bin)), "lib", "libcurl.so"), "not llama.cpp's")
	if err := Changed(ws); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(filepath.Dir(filepath.Dir(bin)), "lib", "libggml-evil.so"), "plugin")
	if err := Changed(ws); !isRefused(err) || !strings.Contains(err.Error(), "libggml-evil.so") {
		t.Fatalf("%v", err)
	}
}

// Pin entries of an earlier version (no Config) are still enforced, matched by From.
func TestLegacyPinEntries(t *testing.T) {
	c, bin, pf := pinFixture(t)
	if _, _, _, err := Verify(c, bin, pf, quiet()); err != nil {
		t.Fatal(err)
	}
	doc, _ := readPins(pf)
	for r, e := range doc["m"] {
		e.Config = ""
		doc["m"][r] = e
	}
	if err := writePins(pf, doc); err != nil {
		t.Fatal(err)
	}
	writeFile(t, c.Model, "swapped")
	if _, _, _, err := Verify(c, bin, pf, quiet()); !isRefused(err) {
		t.Fatalf("legacy pin dropped: %v", err)
	}
	writeFile(t, c.Model, "weights")
	writeFile(t, filepath.Join(filepath.Dir(bin), "libggml-new.so"), "new")
	if _, _, _, err := Verify(c, bin, pf, quiet()); !isRefused(err) || !strings.Contains(err.Error(), "appeared") {
		t.Fatalf("new library with a legacy binary pin: %v", err)
	}
}

// gates checks without pinning: an unpinned model is an error and the pin file is not written.
func TestVerifyReadOnly(t *testing.T) {
	c, bin, pf := pinFixture(t)
	if _, err := VerifyReadOnly(c, bin, pf); err == nil || !strings.Contains(err.Error(), "not pinned yet") {
		t.Fatalf("%v", err)
	}
	if _, err := os.Stat(pf); !os.IsNotExist(err) {
		t.Fatal("read-only check wrote the pin file")
	}
	if _, _, _, err := Verify(c, bin, pf, quiet()); err != nil {
		t.Fatal(err)
	}
	if p, err := VerifyReadOnly(c, bin, pf); err != nil || p.Binary != digest("binary") {
		t.Fatalf("%+v %v", p, err)
	}
	writeFile(t, c.Model, "swapped")
	if _, err := VerifyReadOnly(c, bin, pf); !isRefused(err) {
		t.Fatalf("%v", err)
	}
}

// The pin file lock is held across processes; here: a second lock waits for the first.
func TestLockPins(t *testing.T) {
	pf := filepath.Join(tempDir(t), PinFileName)
	unlock, err := lockPins(pf)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan struct{})
	go func() {
		u, err := lockPins(pf)
		if err == nil {
			u()
		}
		close(got)
	}()
	select {
	case <-got:
		if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
			t.Fatal("second lock did not wait")
		}
	case <-time.After(50 * time.Millisecond):
	}
	unlock()
	<-got
}

// Expected directories that do not exist when the files are pinned (kernels/, a backend directory compiled into
// libggml) are watched too: their appearance is a change.
func TestAbsentPluginDirectories(t *testing.T) {
	c, bin, pf := pinFixture(t)
	backend := filepath.Join(tempDir(t), "ggml-backends")
	writeFile(t, filepath.Join(filepath.Dir(bin), "libggml-base.so"), "x\x00"+backend+"\x00/no/such/file.c\x00")
	if present, absent := backendDirs(filepath.Join(filepath.Dir(bin), "libggml-base.so")); len(present) != 0 || !slices.Contains(absent, backend) ||
		slices.Contains(absent, "/no/such/file.c") || len(absent) != 1 {
		t.Fatalf("%v %v", present, absent)
	}
	for _, dir := range []string{filepath.Join(filepath.Dir(bin), "kernels"), backend} {
		_, ws, _, err := Verify(c, bin, pf, quiet())
		if err != nil || Changed(ws) != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := Changed(ws); !isRefused(err) || !strings.Contains(err.Error(), "appeared") {
			t.Fatalf("%s appeared: %v", dir, err)
		}
		if _, err := PinNow(c, bin, pf); err != nil { // accepted after a reset
			t.Fatal(err)
		}
	}
}

// Files already pinned in a directory that became group-writable keep running, with a warning.
func TestPinnedThenGroupWritable(t *testing.T) {
	d := tempDir(t)
	model := writeFile(t, filepath.Join(d, "m.gguf"), "weights")
	pf := filepath.Join(d, "state", PinFileName)
	s, cancel := startFake(t, Config{ID: "m", Model: model}, pf)
	waitState(t, s, StateLoaded)
	cancel()
	if err := os.Chmod(model, 0o620); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(d, 0o770); err != nil {
		t.Fatal(err)
	}
	s2, cancel2 := startFake(t, Config{ID: "m", Model: model}, pf)
	defer cancel2()
	waitState(t, s2, StateLoaded)
	if st := s2.Status(); len(st.Warnings) < 2 || !strings.Contains(strings.Join(st.Warnings, " "), "group") {
		t.Fatalf("%+v", st)
	}
	// a new model in that directory is not pinned on first use
	other := writeFile(t, filepath.Join(d, "n.gguf"), "other")
	_ = os.Chmod(other, 0o620)
	s3, cancel3 := startFake(t, Config{ID: "n", Model: other}, pf)
	defer cancel3()
	waitState(t, s3, StateError)
	if st := s3.Status(); !strings.Contains(st.Error, "first use") {
		t.Fatalf("%+v", st)
	}
}

// Group-writable code without digests in config.json is refused, also when it is pinned already; with the digests
// it is a warning. The model stays warning-only once pinned.
func TestGroupWritableCode(t *testing.T) {
	c, bin, pf := pinFixture(t)
	if _, _, _, err := Verify(c, bin, pf, quiet()); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(bin)
	if err := os.Chmod(dir, 0o770); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := Verify(c, bin, pf, quiet()); !isRefused(err) || !strings.Contains(err.Error(), "pin --reset m") {
		t.Fatalf("pinned binary in a group-writable directory: %v", err)
	}
	p, err := PinNow(c, bin, pf) // pin --reset works there and gives the digests for config.json
	if err != nil {
		t.Fatal(err)
	}
	cd := c
	cd.SHA256, cd.MMProjSHA256, cd.BinarySHA256, cd.LibrarySHA256 = p.Model, p.MMProj, p.Binary, p.Libraries
	if _, _, warns, err := Verify(cd, bin, pf, quiet()); err != nil || len(warns) == 0 {
		t.Fatalf("with digests: %v %v", warns, err)
	}
	_ = os.Chmod(dir, 0o700)
	if err := os.Chmod(c.Model, 0o620); err != nil { // the pinned model: a warning
		t.Fatal(err)
	}
	if _, _, warns, err := Verify(c, bin, pf, quiet()); err != nil || len(warns) != 1 {
		t.Fatalf("pinned group-writable model: %v %v", warns, err)
	}
}

// Every existing directory named in libggml is watched, also an empty one.
func TestBackendDirsExisting(t *testing.T) {
	d := tempDir(t)
	empty := filepath.Join(d, "plugins")
	if err := os.Mkdir(empty, 0o700); err != nil {
		t.Fatal(err)
	}
	lib := writeFile(t, filepath.Join(d, "libggml.so"), "\x00"+empty+"\x00/tmp\x00")
	if present, _ := backendDirs(lib); !slices.Contains(present, empty) || slices.Contains(present, "/tmp") {
		t.Fatalf("%v", present)
	}
}

// A symlink on the way (a /home that is a symlink, as on some distributions) is judged by its owner, not by its
// mode bits, which are always 0777.
func TestPermsThroughSymlinkedDir(t *testing.T) {
	d, _ := filepath.EvalSymlinks(tempDir(t))
	real := filepath.Join(d, "data-home")
	os.MkdirAll(real, 0o755)
	link := filepath.Join(d, "home")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	f := writeFile(t, filepath.Join(real, "m.gguf"), "w")
	if _, err := checkPerms("model", filepath.Join(link, "m.gguf"), f, ""); err != nil {
		t.Fatalf("a symlinked directory refused: %v", err)
	}
}

// Every hop of a symlink chain is checked: a link that goes through a directory others may write is refused,
// also when the final file is fine.
func TestPermsEveryHop(t *testing.T) {
	d, _ := filepath.EvalSymlinks(tempDir(t))
	real := writeFile(t, filepath.Join(d, "real.gguf"), "w")
	open := filepath.Join(d, "open")
	os.Mkdir(open, 0o777)
	os.Chmod(open, 0o777)
	if err := os.Symlink(real, filepath.Join(open, "hop")); err != nil {
		t.Fatal(err)
	}
	first := filepath.Join(d, "first")
	if err := os.Symlink(filepath.Join(open, "hop"), first); err != nil {
		t.Fatal(err)
	}
	_, err := checkPerms("model", first, real, "")
	if !isRefused(err) || !strings.Contains(err.Error(), open) {
		t.Fatalf("a hop through %s: %v", open, err)
	}
	hops, _ := resolveHops(first)
	if !slices.Contains(hops, filepath.Join(open, "hop")) || !slices.Contains(hops, real) {
		t.Errorf("hops %v", hops)
	}
}
