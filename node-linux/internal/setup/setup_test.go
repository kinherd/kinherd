// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kinherd.dev/hub/node-linux/internal/llm"
)

// sparse makes a file of size bytes without writing them.
func sparse(t *testing.T, path string, size int64) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	f.Close()
}

const mb = 1 << 20

func TestFindGGUF(t *testing.T) {
	root := t.TempDir()
	a := filepath.Join(root, "gguf", "qwen2.5-1.5b-instruct-q4_k_m.gguf")
	sparse(t, a, 2000*mb)
	sparse(t, filepath.Join(root, "gguf", "mmproj-qwen2.5-vl-f16.gguf"), 600*mb) // projector: not a model
	sparse(t, filepath.Join(root, "gguf", "ggml-vocab-llama.gguf"), 60*mb)       // vocabulary only
	sparse(t, filepath.Join(root, "gguf", "tiny-lora.gguf"), 10*mb)              // too small
	sparse(t, filepath.Join(root, "gguf", "notes.txt"), 100*mb)
	sparse(t, filepath.Join(root, "gguf", ".hidden", "x.gguf"), 100*mb)
	// a split model: listed once, with the size of every shard
	s1 := filepath.Join(root, "hf", "big-00001-of-00002.gguf")
	sparse(t, s1, 300*mb)
	sparse(t, filepath.Join(root, "hf", "big-00002-of-00002.gguf"), 200*mb)
	// an incomplete split download is skipped
	sparse(t, filepath.Join(root, "hf", "half-00001-of-00003.gguf"), 300*mb)
	// the HF cache's symlinks: listed once
	blob := filepath.Join(root, "hf", "models--o--r", "blobs", "abc")
	sparse(t, blob, 100*mb)
	snap := filepath.Join(root, "hf", "models--o--r", "snapshots", "rev", "r-q8_0.gguf")
	_ = os.MkdirAll(filepath.Dir(snap), 0o755)
	if err := os.Symlink(blob, snap); err != nil {
		t.Fatal(err)
	}
	_ = os.Symlink(snap, filepath.Join(root, "gguf", "again.gguf"))

	got := FindGGUF([]string{filepath.Join(root, "gguf"), filepath.Join(root, "hf"), filepath.Join(root, "missing")})
	var names []string
	for _, c := range got {
		names = append(names, filepath.Base(c.Path))
	}
	want := "qwen2.5-1.5b-instruct-q4_k_m.gguf big-00001-of-00002.gguf again.gguf"
	if strings.Join(names, " ") != want {
		t.Fatalf("found %v, want %s", names, want)
	}
	if got[1].Size != 500*mb || got[2].Size != 100*mb {
		t.Fatalf("sizes %+v", got)
	}
}

func TestFindLlamaServer(t *testing.T) {
	home := t.TempDir()
	onPath := filepath.Join(t.TempDir(), "llama-server")
	_ = os.WriteFile(onPath, []byte("#!/bin/sh\n"), 0o755)
	e := Env{Home: home, GOOS: "linux", LookPath: func(string) (string, error) { return onPath, nil }}
	if got := e.FindLlamaServer(); got != onPath {
		t.Fatalf("PATH: %q", got)
	}
	e.LookPath = func(string) (string, error) { return "", errors.New("not found") }
	local := filepath.Join(home, "llama.cpp", "build", "bin", "llama-server")
	_ = os.MkdirAll(filepath.Dir(local), 0o755)
	_ = os.WriteFile(local, []byte("x"), 0o644) // not executable
	if got := e.FindLlamaServer(); got == local {
		t.Fatal("a non-executable file was taken")
	}
	_ = os.Chmod(local, 0o755)
	if got := e.FindLlamaServer(); got != local {
		t.Fatalf("build dir: %q", got)
	}
	if c := (Env{Home: home, GOOS: "darwin"}).LlamaServerCandidates(); c[0] != "/opt/homebrew/bin/llama-server" {
		t.Fatalf("darwin candidates %v", c)
	}
}

func TestModelDirs(t *testing.T) {
	env := map[string]string{"LLAMA_CACHE": "/lc", "HF_HOME": "/hf"}
	e := Env{Home: "/h", DataDir: "/h/.local/share/aigw-node", GOOS: "darwin", Getenv: func(k string) string { return env[k] }}
	got := strings.Join(e.ModelDirs(), " ")
	want := "/h/.local/share/aigw-node/gguf /lc /h/Library/Caches/llama.cpp /h/.cache/llama.cpp /hf/hub /h/.lmstudio/models /h/models"
	if got != want {
		t.Fatalf("dirs\n%s\nwant\n%s", got, want)
	}
	e = Env{Home: "/h", DataDir: "/d", GOOS: "linux"}
	if got := strings.Join(e.ModelDirs(), " "); got != "/d/gguf /h/.cache/llama.cpp /h/.cache/huggingface/hub /h/.lmstudio/models /h/models" {
		t.Fatalf("linux dirs %s", got)
	}
}

func TestModelID(t *testing.T) {
	taken := map[string]bool{"qwen2.5-1.5b-instruct-q4_k_m": true}
	for in, want := range map[string]string{
		"/m/Qwen2.5-1.5B-Instruct-Q4_K_M.gguf":    "qwen2.5-1.5b-instruct-q4_k_m-2",
		"/m/Llama 3.2 (1B) Instruct.gguf":         "llama-3.2-1b-instruct",
		"/m/big-model-00001-of-00004.gguf":        "big-model",
		"/m/__.gguf":                              "model",
		"/m/" + strings.Repeat("a", 80) + ".gguf": strings.Repeat("a", 60),
	} {
		got := ModelID(in, taken)
		if got != want {
			t.Errorf("ModelID(%s) = %s, want %s", in, got, want)
		}
	}
}

func TestProposeAndFits(t *testing.T) {
	small := Candidate{Path: "/m/Phi-3-mini-Q4_K_M.gguf", Size: 2300 * mb}
	big := Candidate{Path: "/m/llama-70b.gguf", Size: 40000 * mb}
	mac := Machine{RAMMB: 16384, GOOS: "darwin", GOARCH: "arm64"}
	c := mac.Propose(small, "/opt/homebrew/bin/llama-server", map[string]bool{})
	if err := c.Check(); err != nil {
		t.Fatal(err)
	}
	if c.ID != "phi-3-mini-q4_k_m" || c.Binary != "/opt/homebrew/bin/llama-server" || c.ContextSize != 8192 || c.Parallel != 2 ||
		c.GPULayers == nil || *c.GPULayers != 99 || c.KeepLoadedWhenPaused || c.Name != "Phi-3-mini-Q4_K_M" || len(c.Args) != 1 || c.Args[0] != "--jinja" {
		t.Fatalf("mac proposal %+v", c)
	}
	if c.MemoryMB < 2300 || c.MemoryMB > 4000 {
		t.Fatalf("memory estimate %d", c.MemoryMB)
	}
	pi := Machine{RAMMB: 8192, GOOS: "linux", GOARCH: "arm64"}
	c = pi.Propose(small, "/usr/bin/llama-server", nil)
	if c.GPULayers != nil || c.ContextSize != 4096 || c.Parallel != 1 {
		t.Fatalf("linux proposal %+v", c)
	}
	if !pi.Fits(small.Size) || pi.Fits(big.Size) || (Machine{}).Fits(1) {
		t.Fatal("fits")
	}
	if b, ok := pi.Best([]Candidate{big, small}); !ok || b != small {
		t.Fatalf("best %v %v", b, ok)
	}
	if _, ok := pi.Best([]Candidate{big}); ok {
		t.Fatal("nothing fits")
	}
}

// Pin writes the digests of a proposed entry into it, so config.json pins the files `kinherd-node up` found.
func TestPinProposal(t *testing.T) {
	d := t.TempDir()
	model := filepath.Join(d, "tiny-q4_k_m.gguf")
	bin := filepath.Join(d, "llama-server")
	if os.WriteFile(model, []byte("weights"), 0o600) != nil || os.WriteFile(bin, []byte("binary"), 0o700) != nil {
		t.Fatal("write")
	}
	c := (Machine{RAMMB: 8192, GOOS: "linux", GOARCH: "amd64"}).Propose(Candidate{Path: model, Size: 7}, bin, nil)
	pf := filepath.Join(d, "state", llm.PinFileName)
	if err := Pin(&c, pf); err != nil {
		t.Fatal(err)
	}
	if len(c.SHA256) != 1 || len(c.SHA256[0]) != 64 || len(c.BinarySHA256) != 64 || c.MMProjSHA256 != "" || c.Check() != nil {
		t.Fatalf("%+v", c)
	}
	if _, _, _, err := llm.Verify(c, bin, pf, nil); err != nil || c.PinSource(pf) != llm.PinConfig {
		t.Fatalf("%s %v", c.PinSource(pf), err)
	}
}
