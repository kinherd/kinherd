// SPDX-License-Identifier: Apache-2.0

package pkg

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"kinherd.dev/hub/node-linux/internal/trust"
)

func hexsha(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

// The repository's signed efficientnet-lite4-int8 manifest (models/, signed with the DEV publisher key) and its
// labels file are real-world vectors.
func TestRepoManifestVector(t *testing.T) {
	pub, _ := os.ReadFile("../trust/testdata/dev-publisher.pub")
	keys, err := trust.NewKeyring([]trust.Key{{KeyID: "9f5f41fe560113f7", PublicKey: strings.TrimSpace(string(pub))}})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile("testdata/efficientnet-lite4-int8.manifest.json")
	doc, kid, err := keys.VerifyJSON(b)
	if err != nil || kid != "9f5f41fe560113f7" {
		t.Fatalf("verify: %v", err)
	}
	m, err := ParseManifest(doc)
	if err != nil {
		t.Fatal(err)
	}
	if m.ID != "efficientnet-lite4-int8" || m.Input.Size != 300 || m.Input.DType != "uint8" || m.Output.TopK != 5 || m.MemoryMB != 60 ||
		strings.Join(m.Accelerators, ",") != "npu,cpu" || len(m.Files) != 2 {
		t.Errorf("manifest = %+v", m)
	}
	labels, _ := os.ReadFile("testdata/efficientnet-lite4-int8.labels.txt")
	if hexsha(labels) != m.LabelsSigned() {
		t.Error("labels file does not match the signed labelsSha256")
	}
	// one changed byte anywhere breaks the signature
	if _, _, err := keys.VerifyJSON([]byte(strings.Replace(string(b), `"topK": 5`, `"topK": 6`, 1))); err == nil {
		t.Error("tampered manifest verified")
	}
}

func TestManifestValidation(t *testing.T) {
	doc, _ := trust.ParseObject([]byte(`{"schema":2,"id":"Bad Id","version":"","task":"x","file":"../m.bin","sha256":"ABC","runtime":"onnx",
		"accelerators":["gpu","gpu","tpu"],"input":{"kind":"image","size":0,"preprocess":"crop","layout":"NHWC","dtype":"float32"},
		"output":{"kind":"labels","labels":"l.txt","topK":0},"memoryMB":0,"accelerator":["cpu"]}`))
	_, err := ParseManifest(doc)
	if err == nil {
		t.Fatal("accepted")
	}
	for _, want := range []string{"accelerator: unknown field", "schema: must be 1", "id: must match", "version: must be a non-empty string", "task: must be one of",
		"file: must be a plain file name", "sha256: must be 64", "runtime: only", "accelerators[1]: duplicate gpu", "accelerators[2]: must be",
		"input.size", "input.preprocess", "input.mean: 3 numbers", "output.topK", "memoryMB"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in %v", want, err)
		}
	}
}

// The optional compute object (hub estimator metadata) is accepted, and must be an object.
func TestManifestCompute(t *testing.T) {
	doc := tinyManifest([]byte("m"), []byte("l"))
	doc["compute"] = map[string]any{"gflopsPerInvoke": 5.1, "invokesPerRequest": 1, "weightDtype": "int8", "ops": []any{"CONV_2D"}}
	b, _ := json.Marshal(doc)
	d, _ := trust.ParseObject(b)
	if _, err := ParseManifest(d); err != nil {
		t.Fatalf("compute rejected: %v", err)
	}
	doc["compute"] = "fast"
	b, _ = json.Marshal(doc)
	d, _ = trust.ParseObject(b)
	if _, err := ParseManifest(d); err == nil || !strings.Contains(err.Error(), "compute: must be an object") {
		t.Fatalf("compute string accepted: %v", err)
	}
}

// fakeHub serves one package at /v1/packages/<id>/<version>/<file> with the node token, ETag = SHA-256.
type fakeHub struct {
	files map[string][]byte
	etags map[string]string // override
	token string
	gets  atomic.Int32
	srv   *httptest.Server
}

func newFakeHub(t *testing.T, files map[string][]byte) *fakeHub {
	h := &fakeHub{files: files, etags: map[string]string{}, token: "sk-node"}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.gets.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+h.token {
			http.Error(w, "no", 401)
			return
		}
		name := strings.TrimPrefix(r.URL.Path, "/v1/packages/tiny/1.0/")
		b, ok := h.files[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		et := h.etags[name]
		if et == "" {
			et = `"` + hexsha(b) + `"`
		}
		w.Header().Set("ETag", et)
		w.Write(b)
	}))
	t.Cleanup(h.srv.Close)
	return h
}

type signer struct {
	priv ed25519.PrivateKey
	keys *trust.Keyring
}

func newSigner(t *testing.T) signer {
	pub, priv, _ := ed25519.GenerateKey(nil)
	k, err := trust.NewKeyring([]trust.Key{{KeyID: trust.KeyID(pub), PublicKey: base64.StdEncoding.EncodeToString(pub)}})
	if err != nil {
		t.Fatal(err)
	}
	return signer{priv, k}
}

func (s signer) sign(t *testing.T, doc map[string]any) []byte {
	c, err := trust.SignedBytes(doc)
	if err != nil {
		t.Fatal(err)
	}
	doc["signature"] = map[string]any{"keyId": trust.KeyID(s.priv.Public().(ed25519.PublicKey)), "sig": base64.StdEncoding.EncodeToString(ed25519.Sign(s.priv, c))}
	b, _ := json.MarshalIndent(doc, "", "  ")
	return b
}

func tinyManifest(model, labels []byte) map[string]any {
	return map[string]any{"schema": 1, "id": "tiny", "version": "1.0", "task": "image-classification", "file": "tiny.tflite", "sha256": hexsha(model),
		"runtime": "litert", "accelerators": []any{"cpu"},
		"input":    map[string]any{"kind": "image", "size": 8, "preprocess": "center-crop", "layout": "NHWC", "dtype": "uint8"},
		"output":   map[string]any{"kind": "labels", "labels": "labels.txt", "labelsSha256": hexsha(labels), "topK": 2},
		"memoryMB": 1}
}

func TestInstaller(t *testing.T) {
	model, labels := []byte("TFL3 not really a model"), []byte("cat\ndog\n")
	s := newSigner(t)
	ctx := context.Background()
	setup := func(mutate func(doc map[string]any), files map[string][]byte) (*Installer, *fakeHub) {
		doc := tinyManifest(model, labels)
		if mutate != nil {
			mutate(doc)
		}
		all := map[string][]byte{"manifest.json": s.sign(t, doc), "tiny.tflite": model, "labels.txt": labels}
		for k, v := range files {
			all[k] = v
		}
		h := newFakeHub(t, all)
		return &Installer{HTTP: h.srv.Client(), Base: h.srv.URL, Token: h.token, Root: t.TempDir(), Keys: s.keys}, h
	}

	in, _ := setup(nil, nil)
	changed, note, err := in.Install(ctx, "tiny", "1.0")
	if err != nil || !changed {
		t.Fatalf("install: %v %v %s", changed, err, note)
	}
	p, err := Load(filepath.Join(in.Root, "tiny"), s.keys, true)
	if err != nil || len(p.Labels) != 2 || p.Labels[1] != "dog" || p.SignedBy == "" {
		t.Fatalf("load: %+v %v", p, err)
	}
	if mb, _ := os.ReadFile(filepath.Join(in.Root, "tiny", ManifestName)); p.ManifestSHA256 != sha(mb) {
		t.Fatalf("manifest digest %q", p.ManifestSHA256)
	}
	if changed, note, err := in.Install(ctx, "tiny", "1.0"); err != nil || changed || !strings.Contains(note, "already installed") {
		t.Errorf("reinstall: %v %v %s", changed, err, note)
	}
	if ents, _ := os.ReadDir(in.Root); len(ents) != 1 {
		t.Errorf("leftovers in root: %v", ents)
	}

	cases := []struct {
		name   string
		mutate func(map[string]any)
		files  map[string][]byte
		etag   map[string]string
		keys   *trust.Keyring
		want   string
	}{
		{name: "tampered model", files: map[string][]byte{"tiny.tflite": []byte("evil")}, want: "sha256 mismatch"},
		{name: "tampered labels", files: map[string][]byte{"labels.txt": []byte("cat\nevil\n")}, want: "sha256 mismatch"},
		{name: "wrong etag", etag: map[string]string{"tiny.tflite": `"` + strings.Repeat("0", 64) + `"`}, want: "ETag"},
		{name: "labels not signed", mutate: func(d map[string]any) { delete(d["output"].(map[string]any), "labelsSha256") }, want: "not covered"},
		{name: "other package", mutate: func(d map[string]any) { d["version"] = "2.0" }, want: "expected tiny v1.0"},
		{name: "untrusted key", keys: newSigner(t).keys, want: "not trusted"},
		{name: "bad manifest", mutate: func(d map[string]any) { d["accelerator"] = "cpu" }, want: "unknown field"},
	}
	for _, c := range cases {
		in, h := setup(c.mutate, c.files)
		for k, v := range c.etag {
			h.etags[k] = v
		}
		if c.keys != nil {
			in.Keys = c.keys
		}
		_, _, err := in.Install(ctx, "tiny", "1.0")
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
		if _, err := os.Stat(filepath.Join(in.Root, "tiny")); err == nil {
			t.Errorf("%s: package installed anyway", c.name)
		}
	}

	// unsigned manifest straight from the hub
	h := newFakeHub(t, map[string][]byte{"manifest.json": func() []byte { b, _ := json.Marshal(tinyManifest(model, labels)); return b }()})
	in2 := &Installer{HTTP: h.srv.Client(), Base: h.srv.URL, Token: h.token, Root: t.TempDir(), Keys: s.keys}
	if _, _, err := in2.Install(ctx, "tiny", "1.0"); err == nil || !strings.Contains(err.Error(), "not signed") {
		t.Errorf("unsigned: %v", err)
	}
	in2.Token = "wrong"
	if _, _, err := in2.Install(ctx, "tiny", "1.0"); err == nil || !strings.Contains(err.Error(), "token refused") {
		t.Errorf("bad token: %v", err)
	}
}

func TestLoadDetectsLocalTampering(t *testing.T) {
	model, labels := []byte("model bytes"), []byte("a\nb\n")
	s := newSigner(t)
	dir := filepath.Join(t.TempDir(), "tiny")
	os.MkdirAll(dir, 0o700)
	os.WriteFile(filepath.Join(dir, "manifest.json"), s.sign(t, tinyManifest(model, labels)), 0o600)
	os.WriteFile(filepath.Join(dir, "tiny.tflite"), model, 0o600)
	os.WriteFile(filepath.Join(dir, "labels.txt"), labels, 0o600)
	if _, err := Load(dir, s.keys, true); err != nil {
		t.Fatal(err)
	}
	// same size; the new mtime invalidates the .verified stamp (a cache keyed on size + mtime, as on Android: a
	// rewrite within the same timestamp tick would not be re-hashed until the next mtime change)
	os.WriteFile(filepath.Join(dir, "tiny.tflite"), []byte("model bytez"), 0o600)
	later := time.Now().Add(2 * time.Second)
	os.Chtimes(filepath.Join(dir, "tiny.tflite"), later, later)
	if _, err := Load(dir, s.keys, true); err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Errorf("tampered model loaded: %v", err)
	}
	if _, err := Load(dir, newSigner(t).keys, true); err == nil {
		t.Error("unknown publisher accepted with requireSig")
	}
}

// A chat package: the adapter comes with the model and is checked against the signed files[], what only the app uses is
// noted and not downloaded.
func TestChatPackage(t *testing.T) {
	model, lora := []byte("GGUF model"), []byte("GGUF adapter")
	s := newSigner(t)
	doc := map[string]any{"schema": 1, "id": "tiny", "version": "1.0", "task": "chat", "file": "model.gguf", "sha256": hexsha(model),
		"runtime": "llama.cpp", "accelerators": []any{"cpu"}, "memoryMB": 1,
		"files": []any{map[string]any{"name": "adapter.gguf", "sha256": hexsha(lora)}, map[string]any{"name": "draft.gguf", "sha256": hexsha(model)}},
		"llm": map[string]any{"contextSize": 4096, "threads": 2, "batch": 256, "kvType": "f16", "maxTokens": 512, "lora": "adapter.gguf",
			"loraScale": 0.5, "cpuMask": "6,7", "gpuLayers": 0, "mtp": "draft.gguf", "mtpDraft": 2}}
	h := newFakeHub(t, map[string][]byte{"manifest.json": s.sign(t, doc), "model.gguf": model, "adapter.gguf": lora})
	in := &Installer{HTTP: h.srv.Client(), Base: h.srv.URL, Token: h.token, Root: t.TempDir(), Keys: s.keys}
	in.Free = func(string) (uint64, uint64, error) { return uint64(len(model)) + 1<<30, 0, nil } // the adapter comes out of the spare GiB
	if changed, note, err := in.Install(context.Background(), "tiny", "1.0"); err != nil || !changed {
		t.Fatalf("install: %v %v %s", changed, err, note)
	}
	dir := filepath.Join(in.Root, "tiny")
	p, err := Load(dir, s.keys, true)
	if err != nil {
		t.Fatal(err)
	}
	want := LLM{ContextSize: 4096, Threads: 2, Batch: 256, MaxTokens: 512, KVType: "f16", Lora: "adapter.gguf", LoraSHA256: hexsha(lora),
		LoraScale: 0.5, PhoneOnly: []string{"cpuMask", "gpuLayers", "mtp", "mtpDraft"}}
	if got := p.Manifest.LLM; !reflect.DeepEqual(got, want) {
		t.Errorf("llm = %+v, want %+v", got, want)
	}
	if got := p.Manifest.maxModel(); got != 8<<30 {
		t.Errorf("largest chat model = %d", got)
	}
	if got := (&Manifest{Task: "image-embedding"}).maxModel(); got != 4<<30 {
		t.Errorf("largest picture model = %d", got)
	}
	os.WriteFile(filepath.Join(dir, "adapter.gguf"), []byte("GGUF adapteR"), 0o600)
	later := time.Now().Add(2 * time.Second)
	os.Chtimes(filepath.Join(dir, "adapter.gguf"), later, later)
	if _, err := Load(dir, s.keys, true); err == nil || !strings.Contains(err.Error(), "adapter.gguf: sha256 mismatch") {
		t.Errorf("changed adapter: %v", err)
	}
	h.files["adapter.gguf"] = []byte("evil")
	in.Root = t.TempDir()
	if _, _, err := in.Install(context.Background(), "tiny", "1.0"); err == nil || !strings.Contains(err.Error(), "adapter.gguf: sha256 mismatch") {
		t.Errorf("adapter that is not the signed one: %v", err)
	}
}

func TestRecoverAndETag(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, ".staging-x-1", "x"), 0o700)
	os.MkdirAll(filepath.Join(root, ".old-tiny-123"), 0o700)
	os.MkdirAll(filepath.Join(root, ".old-kept-5"), 0o700)
	os.MkdirAll(filepath.Join(root, "kept"), 0o700)
	Recover(root)
	ents, _ := os.ReadDir(root)
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	if strings.Join(names, ",") != "kept,tiny" {
		t.Errorf("after recover: %v", names)
	}
	h := strings.Repeat("ab", 32)
	for in, want := range map[string]string{`"` + h + `"`: h, `W/"` + h + `"`: h, "sha256:" + strings.ToUpper(h): h, `"abc"`: "", "": ""} {
		if got := ETagSHA(in); got != want {
			t.Errorf("ETagSHA(%q) = %q", in, got)
		}
	}
}
