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
	"strings"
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

// pinFixture is a model, an mmproj and a "binary" in a temp directory, and a pin file next to them.
func pinFixture(t *testing.T) (Config, string, string) {
	d := t.TempDir()
	c := Config{ID: "m", Model: writeFile(t, filepath.Join(d, "m.gguf"), "weights"),
		MMProj: writeFile(t, filepath.Join(d, "p.gguf"), "projector")}
	return c, writeFile(t, filepath.Join(d, "llama-server"), "binary"), filepath.Join(d, "state", PinFileName)
}

func isPinErr(err error) bool { var pe *PinError; return errors.As(err, &pe) }

// Digests in config.json are checked for the model, the mmproj and the binary; a mismatch is a PinError.
func TestVerifyConfigDigests(t *testing.T) {
	c, bin, pf := pinFixture(t)
	c.SHA256, c.MMProjSHA256, c.BinarySHA256 = Hashes{digest("weights")}, digest("projector"), digest("binary")
	p, src, err := Verify(c, bin, pf, quiet())
	if err != nil || src != PinConfig || p.Binary != digest("binary") || p.MMProj != digest("projector") || len(p.Model) != 1 {
		t.Fatalf("%+v %s %v", p, src, err)
	}
	for _, f := range []func(*Config){
		func(c *Config) { c.SHA256 = Hashes{digest("other")} },
		func(c *Config) { c.MMProjSHA256 = digest("other") },
		func(c *Config) { c.BinarySHA256 = digest("other") },
	} {
		cc := c
		f(&cc)
		if _, _, err := Verify(cc, bin, pf, quiet()); !isPinErr(err) || !strings.Contains(err.Error(), "mismatch") {
			t.Errorf("mismatch accepted: %v", err)
		}
		if _, _, err := Verify(cc, bin, "", quiet()); !isPinErr(err) {
			t.Errorf("mismatch accepted without a pin file: %v", err)
		}
	}
	// a swapped file is refused although size and modification time are put back
	st, _ := os.Stat(c.Model)
	writeFile(t, c.Model, "WEIGHTS")
	_ = os.Chtimes(c.Model, st.ModTime(), st.ModTime())
	if _, _, err := Verify(c, bin, pf, quiet()); !isPinErr(err) {
		t.Fatalf("swapped model accepted: %v", err)
	}
	c.SHA256 = Hashes{digest("weights"), digest("x")}
	if _, _, err := Verify(c, bin, pf, quiet()); !isPinErr(err) {
		t.Fatalf("two digests for one file: %v", err)
	}
}

// Without digests the files are pinned on first use in the pin file, and a later change is refused.
func TestVerifyTrustOnFirstUse(t *testing.T) {
	c, bin, pf := pinFixture(t)
	p, src, err := Verify(c, bin, pf, quiet())
	if err != nil || src != PinFirstUse || p.Model[0] != digest("weights") {
		t.Fatalf("%+v %s %v", p, src, err)
	}
	var doc pinDoc
	b, _ := os.ReadFile(pf)
	if err := json.Unmarshal(b, &doc); err != nil || doc["m"][c.Model].SHA256 != digest("weights") || doc["m"][bin].SHA256 != digest("binary") {
		t.Fatalf("pin file %s", b)
	}
	if st, _ := os.Stat(pf); st.Mode().Perm() != 0o600 {
		t.Errorf("pin file mode %v", st.Mode())
	}
	if _, src, err := Verify(c, bin, pf, quiet()); err != nil || src != PinFirstUse {
		t.Fatalf("second start: %s %v", src, err)
	}
	cb := c
	cb.Binary = bin
	if sp := StoredPins(cb, pf); sp.Binary != digest("binary") || len(sp.Model) != 1 || sp.Model[0] != digest("weights") || sp.MMProj != digest("projector") {
		t.Fatalf("stored pins %+v", sp)
	}
	for _, f := range []string{c.Model, c.MMProj, bin} {
		old, _ := os.ReadFile(f)
		time.Sleep(5 * time.Millisecond) // a new modification time
		writeFile(t, f, "swapped")
		if _, _, err := Verify(c, bin, pf, quiet()); !isPinErr(err) || !strings.Contains(err.Error(), "pinned on first use") {
			t.Errorf("%s swapped: %v", f, err)
		}
		writeFile(t, f, string(old)) // the same content again (only the times changed) is fine
		if _, _, err := Verify(c, bin, pf, quiet()); err != nil {
			t.Errorf("%s restored: %v", f, err)
		}
	}
	// a digest in config.json overrides the first-use pin (the owner replaced the file on purpose)
	writeFile(t, c.Model, "new weights")
	c.SHA256 = Hashes{digest("new weights")}
	if _, src, err := Verify(c, bin, pf, quiet()); err != nil || src != PinFirstUse {
		t.Fatalf("config digest after first use: %s %v", src, err)
	}
	// no pin file: nothing to keep a first-use pin in
	if _, src, err := Verify(Config{ID: "m", Model: c.Model}, bin, "", quiet()); err != nil || src != PinNone {
		t.Fatalf("no pin file: %s %v", src, err)
	}
}

// An unchanged file is not hashed again: the cache entry is trusted while size and times match.
func TestVerifyCache(t *testing.T) {
	c, bin, pf := pinFixture(t)
	if _, _, err := Verify(c, bin, pf, quiet()); err != nil {
		t.Fatal(err)
	}
	var doc pinDoc
	b, _ := os.ReadFile(pf)
	_ = json.Unmarshal(b, &doc)
	e := doc["m"][c.Model]
	e.SHA256 = digest("cached") // a cache hit returns the stored digest without reading the file
	doc["m"][c.Model] = e
	if err := writePins(pf, doc); err != nil {
		t.Fatal(err)
	}
	if p, _, err := Verify(c, bin, pf, quiet()); err != nil || p.Model[0] != digest("cached") {
		t.Fatalf("hashed again: %+v %v", p, err)
	}
}

func TestPinNowAndShards(t *testing.T) {
	d := t.TempDir()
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
	c := Config{ID: "big", Model: first, SHA256: p.Model, BinarySHA256: p.Binary}
	if _, src, err := Verify(c, bin, pf, quiet()); err != nil || src != PinConfig {
		t.Fatalf("%s %v", src, err)
	}
	writeFile(t, filepath.Join(d, "big-00002-of-00002.gguf"), "B")
	if _, _, err := Verify(c, bin, pf, quiet()); !isPinErr(err) || !strings.Contains(err.Error(), "shard 2/2") {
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

// The server refuses to start llama-server for a swapped file, says so in its status and does not retry.
func TestServerRefusesSwappedModel(t *testing.T) {
	t.Setenv("AIGW_FAKE_LLAMA", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	d := t.TempDir()
	model := writeFile(t, filepath.Join(d, "m.gguf"), "weights")
	s := New(Config{ID: "m", Model: model, Binary: exe, SHA256: Hashes{digest("other")}}, quiet())
	s.PinFile = filepath.Join(d, PinFileName)
	s.MaxBackoff = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.SetActive(true)
	go s.Run(ctx)
	waitState(t, s, StateError)
	time.Sleep(50 * time.Millisecond)
	st := s.Status()
	if st.PID != 0 || st.Restarts != 0 || !strings.Contains(st.Error, "sha256 mismatch") || st.Pin != PinNone {
		t.Fatalf("%+v", st)
	}
}

func TestChildEnv(t *testing.T) {
	got := childEnv([]string{"PATH=/bin", "LLAMA_ARG_HF_REPO=x/y", "LLAMA_ARG_HOST=0.0.0.0", "HF_TOKEN=t", "HOME=/h"})
	if strings.Join(got, " ") != "PATH=/bin HOME=/h" {
		t.Fatalf("%v", got)
	}
}
