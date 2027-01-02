// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/guest"
	"kinherd.dev/hub/node-linux/internal/hub"
	"kinherd.dev/hub/node-linux/internal/llm"
	"kinherd.dev/hub/node-linux/internal/pkg"
	"kinherd.dev/hub/node-linux/internal/runtime"
	"kinherd.dev/hub/node-linux/internal/trust"
)

// The test binary doubles as a llama-server (fakeLlama) and as the node's start helper.
func TestMain(m *testing.M) {
	switch {
	case len(os.Args) > 1 && os.Args[1] == "llm-exec":
		llm.ExecMain(os.Args[2:])
	case slices.Contains(os.Args, "--no-webui"):
		fakeLlama()
	default:
		code := m.Run()
		if testExeDir != "" {
			os.RemoveAll(testExeDir)
		}
		os.Exit(code)
	}
}

func arg(name string) string {
	if i := slices.Index(os.Args, name); i >= 0 && i+1 < len(os.Args) {
		return os.Args[i+1]
	}
	return ""
}

func fakeLlama() {
	go func(parent int) { // never outlives its test
		for os.Getppid() == parent {
			time.Sleep(100 * time.Millisecond)
		}
		os.Exit(4)
	}(os.Getppid())
	network, addr := "tcp", "127.0.0.1:"+arg("--port")
	if h := arg("--host"); strings.HasSuffix(h, ".sock") {
		network, addr = "unix", h
	}
	l, err := net.Listen(network, addr)
	if err != nil {
		os.Exit(2)
	}
	_ = http.Serve(l, chatHandler(nil))
}

// chatHandler answers like llama-server: the answer is max_tokens of the request; "wait" is never answered.
func chatHandler(asked func(map[string]any)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			return
		}
		b, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(b, &req)
		if asked != nil {
			asked(req)
		}
		if strings.Contains(string(b), `"wait"`) {
			<-r.Context().Done()
			return
		}
		max, _ := json.Marshal(req["max_tokens"])
		_, _ = io.WriteString(w, `{"object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"`+string(max)+`"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1},"timings":{"predicted_n":64,"predicted_per_second":12.34}}`)
	})
}

// chatPackage is a chat package id signed by priv (nil: not signed), with set over its manifest.
func chatPackage(t *testing.T, id, version string, priv ed25519.PrivateKey, set map[string]any) map[string][]byte {
	t.Helper()
	model := []byte("GGUF not really a model " + id + version)
	sum := sha256.Sum256(model)
	doc := map[string]any{"schema": 1, "id": id, "version": version, "name": "A chat model", "task": "chat", "file": "m.gguf",
		"sha256": hex.EncodeToString(sum[:]), "runtime": "llama.cpp", "accelerators": []any{"cpu"}, "memoryMB": 100}
	maps.Copy(doc, set)
	if priv != nil {
		c, err := trust.SignedBytes(doc)
		if err != nil {
			t.Fatal(err)
		}
		doc["signature"] = map[string]any{"keyId": pubKey(priv).KeyID, "sig": base64.StdEncoding.EncodeToString(ed25519.Sign(priv, c))}
	}
	mf, _ := json.Marshal(doc)
	return map[string][]byte{pkg.ManifestName: mf, "m.gguf": model}
}

func digest(files map[string][]byte) string {
	s := sha256.Sum256(files[pkg.ManifestName])
	return hex.EncodeToString(s[:])
}

// chatNode is a node that trusts the keys 1 (the vector's, which update 2 removes) and 200, with these packages and
// config.json entries; its chat models run until the test ends.
func chatNode(t *testing.T, entries []llm.Config, pkgs map[string]map[string][]byte) *Node {
	t.Helper()
	pinned, _ := trustVector(t)
	dir := t.TempDir()
	for d := dir; len(d) > len(os.TempDir()) && os.Chmod(d, 0o700) == nil; d = filepath.Dir(d) { // the testing package's are group-writable under umask 0002
	}
	p := config.Paths{Config: filepath.Join(dir, "c"), Data: filepath.Join(dir, "d"), State: filepath.Join(dir, "s")}
	for id, files := range pkgs {
		writePackage(t, p.Models(), id, files)
	}
	s := config.Defaults()
	s.LLM = entries
	n, err := New(p, s, &config.Credentials{Publishers: []trust.Key{pinned[0], pubKey(seedKey(200))}, PairedAt: "2026-11-01T00:00:00Z", Token: "sk-node"},
		slog.New(slog.NewTextHandler(io.Discard, nil)), "test")
	if err != nil {
		t.Fatal(err)
	}
	exe := testExe(t)
	n.FindLlamaServer = func() string { return exe }
	n.LoadInstalled()
	ctx, cancel := context.WithCancel(context.Background())
	n.work = ctx
	var wg sync.WaitGroup
	n.runChats(&wg)
	t.Cleanup(func() { cancel(); n.runChats(nil); wg.Wait() })
	return n
}

var testExeDir string

// testExe is the test binary where only its user may write: the node refuses a llama-server that others can change.
func testExe(t *testing.T) string {
	t.Helper()
	path := filepath.Join(testExeDir, "llama-server")
	if testExeDir != "" {
		return path
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if testExeDir, err = os.MkdirTemp("", "node-test-llama-"); err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(testExeDir, "llama-server")
	if err := os.WriteFile(path, b, 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

// urlModels lets chat packages talk to h instead of a llama-server of their own.
func urlModels(t *testing.T, h http.Handler) {
	t.Helper()
	srv := httptest.NewServer(h)
	old := newServer
	newServer = func(c llm.Config, log *slog.Logger) *llm.Server {
		l := llm.New(llm.Config{ID: c.ID, Name: c.Name, Version: c.Version, MemoryMB: c.MemoryMB, MaxTokens: c.MaxTokens, URL: srv.URL}, log)
		l.LoadPoll = 10 * time.Millisecond
		return l
	}
	t.Cleanup(func() { newServer = old; srv.CloseClientConnections(); srv.Close() })
}

func ask(n *Node, model, text string, other bool) hub.ChatAnswer {
	b, _ := json.Marshal(map[string]any{"messages": []any{map[string]string{"role": "user", "content": text}}, "max_tokens": 3000})
	return n.Chat(hub.WithOtherOwner(context.Background(), &other), model, b, nil)
}

func hubModel(n *Node, serving bool, id string) *hub.Model {
	for _, m := range n.Models(serving) {
		if m.ID == id {
			return &m
		}
	}
	return nil
}

func ready(t *testing.T, n *Node, id string) *llm.Server {
	t.Helper()
	l, _ := n.chat(id)
	if l == nil {
		t.Fatalf("no chat model %s", id)
	}
	for range 1000 {
		if l.Ready() {
			return l
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s does not load: %+v", id, l.Status())
	return nil
}

func serves(n *Node, on bool) { n.SetDecision(guest.Decision{Serving: on, Reason: "user active"}) }

// The hub hears the signed manifest's digest, and that others may use the model, only while it serves them. The model of a
// package nobody signed and the models of config.json stay their owner's.
func TestChatPackageForOtherOwners(t *testing.T) {
	urlModels(t, chatHandler(nil))
	signed := chatPackage(t, "chat-a", "1.0", seedKey(200), map[string]any{"llm": map[string]any{"maxTokens": 2000}})
	n := chatNode(t, nil, map[string]map[string][]byte{"chat-a": signed})
	n.Settings.RequireSignature = false
	writePackage(t, n.Paths.Models(), "chat-u", chatPackage(t, "chat-u", "1.0", nil, nil))
	n.LoadInstalled()
	if m := hubModel(n, false, "chat-a"); m == nil || !m.Local || m.ManifestSHA256 != "" || m.Task != "chat" || m.MemoryMB != 100 || m.Version != "1.0" || m.Name != "A chat model" {
		t.Errorf("before it runs: %+v", m)
	}
	if m := hubModel(n, true, "chat-a"); m != nil {
		t.Errorf("offered before it runs: %+v", m)
	}
	serves(n, true)
	l := ready(t, n, "chat-a")
	ready(t, n, "chat-u")
	if m := hubModel(n, true, "chat-a"); m == nil || m.Local || m.ManifestSHA256 != digest(signed) {
		t.Errorf("while it serves: %+v", m)
	}
	if m := hubModel(n, true, "chat-u"); m == nil || !m.Local || m.ManifestSHA256 != "" {
		t.Errorf("not signed: %+v", m)
	}
	for _, c := range []struct {
		model  string
		other  bool
		status int
		max    string
	}{{"chat-a", true, 200, "400"}, {"chat-a", false, 200, "2000"}, {"chat-u", true, 503, ""}, {"chat-u", false, 200, "3000"}} {
		if a := ask(n, c.model, "x", c.other); a.Status != c.status || c.status == 200 && !strings.Contains(string(a.Body), `"content":"`+c.max+`"`) {
			t.Errorf("%s, other owner %v: %d %s", c.model, c.other, a.Status, a.Body)
		}
	}
	// its sandbox turns out to have a gap: owner only, and the node's loop sees the change
	before := n.llmReady()
	l.OwnerOnly = "a gap"
	if m := hubModel(n, true, "chat-a"); m == nil || !m.Local || m.ManifestSHA256 != "" {
		t.Errorf("with a gap: %+v", m)
	}
	if n.llmReady() == before {
		t.Error("the hub is not told")
	}
	if a := ask(n, "chat-a", "x", true); a.Status != 503 {
		t.Errorf("with a gap, another owner: %d %s", a.Status, a.Body)
	}
	serves(n, false)
	wait(t, "the pause", func() bool { return l.Status().State == llm.StateUnloaded })
	if m := hubModel(n, false, "chat-a"); m == nil || !m.Local || m.ManifestSHA256 != "" {
		t.Errorf("paused: %+v", m)
	}
}

// What the node tells the hub over the link when a chat package has loaded.
func TestHubHearsAboutAChatPackage(t *testing.T) {
	urlModels(t, chatHandler(nil))
	h := newLinkHub(t, false)
	n := servingNode(t, h)
	files := chatPackage(t, "chat-a", "1.0", seedKey(200), nil)
	writePackage(t, n.Paths.Models(), "chat-a", files)
	p, err := pkg.Load(filepath.Join(n.Paths.Models(), "chat-a"), n.Keys, true)
	if err != nil {
		t.Fatal(err)
	}
	n.FindLlamaServer = func() string { return testExe(t) }
	serve(t, n)
	<-h.conns
	n.install(p, runtime.LoadOptions{}) // while the node serves: it starts at once
	h.next("heartbeat with the chat model", func(m map[string]any) bool {
		models, _ := m["models"].([]any)
		for _, x := range models {
			if x, _ := x.(map[string]any); x["id"] == "chat-a" && x["manifestSha256"] == digest(files) && x["local"] != true {
				return true
			}
		}
		return false
	})
}

// A package stands before the config.json entry with its id, whatever it is; when it goes, the entry serves again.
func TestChatPackageBeforeConfigEntry(t *testing.T) {
	urlModels(t, chatHandler(nil))
	n := chatNode(t, []llm.Config{{ID: "chat-a", URL: "http://127.0.0.1:1"}, {ID: "pkg-a", URL: "http://127.0.0.1:1"}},
		map[string]map[string][]byte{"chat-a": chatPackage(t, "chat-a", "1.0", seedKey(1), nil), "pkg-a": testPackage(t, "pkg-a", seedKey(200))})
	serves(n, true)
	l := ready(t, n, "chat-a")
	if n.llms[0].Active() || n.llms[1].Active() {
		t.Error("an entry runs behind a package")
	}
	if m := hubModel(n, true, "chat-a"); m == nil || m.ManifestSHA256 == "" {
		t.Errorf("the hub hears %+v", m)
	}
	removeA(t, n)
	if l.Active() || !n.llms[0].Active() {
		t.Errorf("after the package left: package %v, entry %v", l.Active(), n.llms[0].Active())
	}
}

// Without a llama-server the package stays installed, says what to install, and the hub does not hear of it.
func TestChatPackageWithoutLlamaServer(t *testing.T) {
	n := chatNode(t, nil, nil)
	n.FindLlamaServer = func() string { return "" }
	writePackage(t, n.Paths.Models(), "chat-a", chatPackage(t, "chat-a", "1.0", seedKey(200), nil))
	n.LoadInstalled()
	serves(n, true)
	st := n.Status()
	if len(st.Models) != 1 || st.Models[0].State != "unloaded" || !strings.Contains(st.Models[0].Error, "install llama.cpp") || len(st.LLM) != 0 {
		t.Errorf("status %+v %+v", st.Models, st.LLM)
	}
	if len(n.Models(false)) != 0 || n.IsChat("chat-a") {
		t.Errorf("the hub hears %+v", n.Models(false))
	}
	if due := n.DueBenchmarks(true); len(due) != 0 {
		t.Errorf("benchmarks %+v", due)
	}
}

// The manifest's settings and digests reach llama-server; its program is the one of config.json's first entry that names
// one, with its pins and sandbox.
func TestChatConfig(t *testing.T) {
	h := strings.Repeat("ab", 32)
	p := &pkg.Package{Dir: "/models/c", Manifest: &pkg.Manifest{ID: "c", Version: "2", Name: "C", Task: pkg.TaskChat, File: "m.gguf", SHA256: h, MemoryMB: 900}}
	found := func() string { return "/opt/llama-server" }
	c, err := ChatConfig(p, []llm.Config{{ID: "x", Model: "/x.gguf"}, {ID: "y", URL: "http://127.0.0.1:1"}}, found)
	if err != nil || c.Binary != "/opt/llama-server" || c.Model != "/models/c/m.gguf" || !slices.Equal(c.SHA256, llm.Hashes{h}) || c.ContextSize != 4096 ||
		c.MaxTokens != 4096 || c.MemoryMB != 900 || c.Version != "2" || !c.Tools ||
		strings.Join(c.Args, " ") != "--cache-type-k q8_0 --cache-type-v q8_0 --flash-attn on" {
		t.Errorf("defaults: %+v %v", c, err)
	}
	p.Manifest.LLM = pkg.LLM{ContextSize: 2048, Threads: 3, Batch: 256, MaxTokens: 700, KVType: "f16", Lora: "a.gguf", LoraSHA256: h, LoraScale: 0.5}
	c, err = ChatConfig(p, []llm.Config{{ID: "x", Model: "/x.gguf", SHA256: llm.Hashes{h}}, {ID: "z", Model: "/z.gguf", Binary: "/z/llama-server", BinarySHA256: h,
		LibrarySHA256: map[string]string{"libllama.so": h}, Sandbox: "require", KeepLoadedWhenPaused: true, GPULayers: new(int), ContextSize: 9}}, found)
	if err != nil || c.Binary != "/z/llama-server" || c.BinarySHA256 != h || c.LibrarySHA256["libllama.so"] != h || c.Sandbox != "require" ||
		!c.KeepLoadedWhenPaused || c.GPULayers != nil || c.ContextSize != 2048 || c.Threads != 3 || c.MaxTokens != 700 || c.Lora != "/models/c/a.gguf" ||
		c.LoraSHA256 != h || c.LoraScale != 0.5 || strings.Join(c.Args, " ") != "--batch-size 256" {
		t.Errorf("all set: %+v %v", c, err)
	}
}

// Chat models that start together and do not fit together do not both run, and the one left out says so.
func TestChatMemory(t *testing.T) {
	oldTotal, oldFree := totalMB, availableMB
	t.Cleanup(func() { totalMB, availableMB = oldTotal, oldFree })
	totalMB, availableMB = func() int { return 8000 }, func() int { return 7900 }
	need := map[string]any{"memoryMB": 5000}
	n := chatNode(t, []llm.Config{{ID: "x", Model: "/x.gguf", Binary: testExe(t), Sandbox: "off"}},
		map[string]map[string][]byte{"chat-a": chatPackage(t, "chat-a", "1.0", seedKey(200), need), "chat-b": chatPackage(t, "chat-b", "1.0", seedKey(200), need)})
	a, _ := n.chat("chat-a")
	b, _ := n.chat("chat-b")
	for range 3 {
		serves(n, true)
		wait(t, "one that runs and one left out", func() bool {
			if a.Status().State != llm.StateLoaded {
				a, b = b, a
			}
			return a.Status().State == llm.StateLoaded && b.Status().State == llm.StateError
		})
		if st := b.Status(); st.PID != 0 || !strings.Contains(st.Error, "needs 5000 MB") || !strings.Contains(st.Error, "MB is free") {
			t.Errorf("left out: %+v", st)
		}
		if m := hubModel(n, true, b.ID); m != nil {
			t.Errorf("the hub hears of a model that does not fit: %+v", m)
		}
		serves(n, false)
		wait(t, "the pause", func() bool { return a.Status().State == llm.StateUnloaded && b.Status().State == llm.StateUnloaded })
	}
}

// runEntry runs the config.json entry i until the test ends (chatNode runs the packages only).
func runEntry(t *testing.T, n *Node, i int) *llm.Server {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); n.llms[i].Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	return n.llms[i]
}

// A model of config.json is not checked, so a package's model that starts with it and does not fit beside it waits.
func TestChatMemoryBesideConfigEntry(t *testing.T) {
	oldTotal, oldFree := totalMB, availableMB
	t.Cleanup(func() { totalMB, availableMB = oldTotal, oldFree })
	totalMB, availableMB = func() int { return 8000 }, func() int { return 7900 }
	model := filepath.Join(t.TempDir(), "x.gguf")
	if err := os.WriteFile(model, []byte("GGUF x"), 0o600); err != nil {
		t.Fatal(err)
	}
	var entries []llm.Config
	for i := range 1000 { // so many that a package woken before them would be checked before x is on
		entries = append(entries, llm.Config{ID: fmt.Sprint("idle-", i), Model: model})
	}
	n := chatNode(t, append(entries, llm.Config{ID: "x", Model: model, Binary: testExe(t), Sandbox: "off", MemoryMB: 5000}),
		map[string]map[string][]byte{"chat-a": chatPackage(t, "chat-a", "1.0", seedKey(200), map[string]any{"memoryMB": 5000})})
	a, _ := n.chat("chat-a")
	serves(n, true) // the entry is on and has not begun to start
	wait(t, "the package's start", func() bool { return a.Status().State != llm.StateUnloaded })
	if st := a.Status(); st.State != llm.StateError || !strings.Contains(st.Error, "needs 5000 MB") {
		t.Errorf("before the entry starts: %+v", st)
	}
	serves(n, false)
	x := runEntry(t, n, len(entries))
	settled := func(l *llm.Server) bool {
		s := l.Status().State
		return s == llm.StateLoaded || s == llm.StateError
	}
	for i := range 15 {
		serves(n, true)
		wait(t, "both starts", func() bool { return settled(x) && settled(a) })
		if sx, sa := x.Status(), a.Status(); sx.State != llm.StateLoaded || sa.PID != 0 || !strings.Contains(sa.Error, "needs 5000 MB") {
			t.Fatalf("start %d: the entry %+v, the package %+v", i+1, sx, sa)
		}
		serves(n, false)
		wait(t, "the pause", func() bool { return x.Status().State == llm.StateUnloaded && a.Status().State == llm.StateUnloaded })
	}
}

// An entry that cannot start, a url server and the entry behind a package keep no memory from a package's model.
func TestChatMemoryBesideEntriesThatNeedNone(t *testing.T) {
	oldTotal, oldFree := totalMB, availableMB
	t.Cleanup(func() { totalMB, availableMB = oldTotal, oldFree })
	totalMB, availableMB = func() int { return 8000 }, func() int { return 7900 }
	oldNew := newServer
	newServer = func(c llm.Config, log *slog.Logger) *llm.Server {
		l := llm.New(c, log)
		l.MaxBackoff = time.Second
		return l
	}
	t.Cleanup(func() { newServer = oldNew })
	n := chatNode(t, []llm.Config{{ID: "x", Model: filepath.Join(t.TempDir(), "gone.gguf"), Binary: testExe(t), Sandbox: "off", MemoryMB: 5000},
		{ID: "y", URL: "http://127.0.0.1:1", MemoryMB: 5000}, {ID: "chat-a", Model: "/a.gguf", MemoryMB: 5000}},
		map[string]map[string][]byte{"chat-a": chatPackage(t, "chat-a", "1.0", seedKey(200), map[string]any{"memoryMB": 5000})})
	runEntry(t, n, 0)
	serves(n, true)
	ready(t, n, "chat-a")
}

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

// With a llama-server of its own: what ends the trust in a package ends its llama-server first, and the request that runs
// on it; no later request reaches it.
func TestChatPackageLlamaServerStops(t *testing.T) {
	now := time.Now()
	v1 := chatPackage(t, "chat-a", "1.0", seedKey(1), nil)
	v2 := chatPackage(t, "chat-a", "2.0", seedKey(1), nil)
	for _, c := range []struct {
		name string
		end  func(t *testing.T, n *Node)
		left bool // still a model of the node
	}{
		{"its signer left the keyring", removeA, false},
		{"revoked by its digest", func(t *testing.T, n *Node) {
			n.Frame(hub.TypeRevocations, revFrame(revList(t, seedKey(200), 1, now.Add(-time.Minute), now.Add(time.Hour),
				[]map[string]any{{"id": "chat-a", "version": "1.0", "manifestSha256": digest(v1)}}, nil)), nil)
		}, false},
		{"replaced by version 2.0", func(t *testing.T, n *Node) {
			writePackage(t, n.Paths.Models(), "chat-a", v2)
			p, err := pkg.Load(filepath.Join(n.Paths.Models(), "chat-a"), n.Keys, true)
			if err != nil {
				t.Fatal(err)
			}
			n.install(p, runtime.LoadOptions{})
		}, true},
		{"paused", func(t *testing.T, n *Node) {
			l, _ := n.chat("chat-a")
			serves(n, false)
			wait(t, "the end of llama-server", func() bool { return l.Status().PID == 0 })
		}, true},
		{"its model file changed", func(t *testing.T, n *Node) {
			l, _ := n.chat("chat-a")
			if err := os.WriteFile(filepath.Join(n.Paths.Models(), "chat-a", "m.gguf"), []byte("another"), 0o600); err != nil {
				t.Fatal(err)
			}
			wait(t, "the end of llama-server", func() bool { return l.Status().State == llm.StateError && l.Status().PID == 0 })
			if hubModel(n, false, "chat-a") != nil {
				t.Error("the hub still hears of it")
			}
		}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			oldNew := newServer
			newServer = func(c llm.Config, log *slog.Logger) *llm.Server {
				l := llm.New(c, log)
				l.PinRecheck = 100 * time.Millisecond
				return l
			}
			t.Cleanup(func() { newServer = oldNew })
			n := chatNode(t, []llm.Config{{ID: "x", Model: "/x.gguf", Binary: testExe(t), Sandbox: "off"}}, map[string]map[string][]byte{"chat-a": v1})
			serves(n, true)
			l := ready(t, n, "chat-a")
			st := l.Status()
			if st.OwnerOnly == "" || !hubModel(n, true, "chat-a").Local || ask(n, "chat-a", "x", true).Status != 503 {
				t.Fatalf("without a sandbox it serves others: %+v", st)
			}
			if a := ask(n, "chat-a", "x", false); a.Status != 200 {
				t.Fatalf("the owner: %d %s", a.Status, a.Body)
			}
			var ended atomic.Int32
			for range 2 { // one runs, one waits for it
				go func() { ended.Add(int32(ask(n, "chat-a", "wait", false).Status)) }()
			}
			time.Sleep(200 * time.Millisecond)
			c.end(t, n)
			if alive(st.PID) {
				t.Error("llama-server still runs")
			}
			wait(t, "the end of both requests", func() bool { return ended.Load() == 2*503 })
			if a := ask(n, "chat-a", "x", false); !c.left && a.Status != 404 {
				t.Errorf("afterwards: %d %s", a.Status, a.Body)
			}
			_, err := os.Stat(filepath.Join(n.Paths.Models(), "chat-a"))
			if _, s := n.chat("chat-a"); (s != nil) != c.left || (err == nil) != c.left {
				t.Errorf("slot %v, package %v", s, err)
			}
			if c.name == "replaced by version 2.0" {
				l2 := ready(t, n, "chat-a")
				if m := hubModel(n, true, "chat-a"); l2 == l || m == nil || m.Version != "2.0" {
					t.Errorf("the hub hears %+v", m)
				}
			}
		})
	}
}

// A key that leaves while a recipe installs something stops its chat models at once; quarantine waits for the install.
func TestChatPackageStopsDuringAnInstall(t *testing.T) {
	urlModels(t, chatHandler(nil))
	now := time.Now()
	files := chatPackage(t, "chat-a", "1.0", seedKey(1), nil)
	for name, end := range map[string]func(n *Node){
		"trust": func(n *Node) { removeA(t, n) },
		"revoked": func(n *Node) {
			go n.Frame(hub.TypeRevocations, revFrame(revList(t, seedKey(200), 1, now.Add(-time.Minute), now.Add(time.Hour), []map[string]any{{"id": "chat-a", "version": "1.0"}}, nil)), nil)
		},
	} {
		n := chatNode(t, nil, map[string]map[string][]byte{"chat-a": files})
		serves(n, true)
		l := ready(t, n, "chat-a")
		n.enforceMu.Lock()
		end(n)
		wait(t, name+": the stop", func() bool { return !l.Active() })
		if a := ask(n, "chat-a", "x", false); a.Status != 503 {
			t.Errorf("%s: %d %s", name, a.Status, a.Body)
		}
		n.enforceMu.Unlock()
		wait(t, name+": quarantine", func() bool { return len(n.quarantined()) == 1 })
	}
}
