// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/node-linux/internal/gates"
)

// The six recipe gates on a node launch with a pinned LoRA adapter, sandboxed (a unix socket or 127.0.0.1): set
// KINHERD_TEST_LLAMA_SERVER, KINHERD_TEST_GGUF (the base), KINHERD_TEST_LORA (the adapter),
// KINHERD_TEST_LORA_SCALE (default 0.75) and KINHERD_TEST_LORA_OUT (where the proof record goes). GPU and minutes
// of runtime: run it only on a machine set aside for it. KINHERD_TEST_LORA_EVAL is a command run afterwards with
// KINHERD_EVAL_URL set: a loopback forwarder to the engine (http://127.0.0.1:<port>/v1) that adds the key.
// KINHERD_TEST_TASK (a task gate fixture), KINHERD_TEST_TASK_SHA256 and KINHERD_TEST_TASK_MIN add the task gate.
func TestLoraGates(t *testing.T) {
	bin, model, lora, out := os.Getenv("KINHERD_TEST_LLAMA_SERVER"), os.Getenv("KINHERD_TEST_GGUF"), os.Getenv("KINHERD_TEST_LORA"), os.Getenv("KINHERD_TEST_LORA_OUT")
	if bin == "" || model == "" || lora == "" || out == "" {
		t.Skip("set KINHERD_TEST_LLAMA_SERVER, KINHERD_TEST_GGUF, KINHERD_TEST_LORA and KINHERD_TEST_LORA_OUT")
	}
	scale := 0.75
	if v := os.Getenv("KINHERD_TEST_LORA_SCALE"); v != "" {
		var err error
		if scale, err = strconv.ParseFloat(v, 64); err != nil {
			t.Fatal(err)
		}
	}
	old := mappedFiles
	mappedFiles = systemMappedFiles
	defer func() { mappedFiles = old }()
	ngl := 99
	c := Config{ID: "home-assistant-e2b", Model: model, Binary: bin, Lora: lora, LoraScale: scale, ContextSize: 32768,
		Parallel: 1, GPULayers: &ngl, Tools: true, MemoryMB: 4000, Sandbox: SandboxAuto, StartTimeoutSec: 300,
		Args: []string{"-fa", "on", "-ctk", "q8_0", "-ctv", "q8_0", "--chat-template-kwargs", `{"enable_thinking":false}`}}
	if err := c.Check(); err != nil {
		t.Fatal(err)
	}
	d := tempDir(t)
	s := New(c, quiet())
	s.OtherOwner = ownJobs
	s.PinFile = filepath.Join(d, "state", PinFileName)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	s.SetActive(true)
	for i := 0; i < 3000 && s.Status().State != StateLoaded && s.Status().State != StateError; i++ {
		time.Sleep(100 * time.Millisecond)
	}
	st := s.Status()
	if st.State != StateLoaded {
		t.Fatalf("%+v %s", st, s.lastOutput())
	}
	if st.Sandbox == nil || st.Sandbox.Kind == KindNone {
		t.Fatalf("not sandboxed: %s %+v", st.URL, st.Sandbox)
	}
	key, err := os.ReadFile(KeyFile(filepath.Dir(s.PinFile), c.ID))
	if err != nil {
		t.Fatal(err)
	}
	// a unix socket when the build takes one; otherwise the sandbox's TCP port on 127.0.0.1
	client, host := &http.Client{Transport: &http.Transport{Proxy: nil}}, strings.TrimPrefix(st.URL, "http://")
	if sock, ok := strings.CutPrefix(st.URL, "unix:"); ok {
		host = "llama-server.socket"
		client.Transport = &http.Transport{Proxy: nil, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		}}
	} else if !strings.HasPrefix(host, "127.0.0.1:") {
		t.Fatalf("llama-server URL %s", st.URL)
	}
	o := gates.Options{BaseURL: "http://" + host + "/v1", APIKey: strings.TrimSpace(string(key)),
		Model: c.ID, ContextSize: c.ContextSize, MinTPS: 20, LoadWait: 5 * time.Minute, Timeout: 15 * time.Minute, Client: client}
	if f := os.Getenv("KINHERD_TEST_TASK"); f != "" { // the recipe's task gate: fixture, its pin, floors
		if os.Getenv("KINHERD_TEST_TASK_SHA256") == "" {
			t.Fatal("KINHERD_TEST_TASK needs KINHERD_TEST_TASK_SHA256")
		}
		if o.Task, err = gates.LoadTask(f, os.Getenv("KINHERD_TEST_TASK_SHA256"), os.Getenv("KINHERD_TEST_TASK_MIN"), `{"enable_thinking":false}`); err != nil {
			t.Fatal(err)
		}
	}
	rec := gates.Run(context.Background(), o)
	rec.Backend, rec.LaunchSHA256, rec.Sandbox, rec.SandboxMissing = st.Backend, gates.LaunchSHA256(c.LaunchArgv()), st.Sandbox.Kind, st.Sandbox.Missing
	if st.Pins != nil {
		rec.ModelSHA256, rec.LoraSHA256, rec.BinarySHA256, rec.LibrarySHA256 = st.Pins.Model, st.Pins.Lora, st.Pins.Binary, st.Pins.Libraries
	}
	// llama-server's resident memory after the needle and speed gates (the context filled): what memoryMB sizes
	if pid := s.Status().EnginePID; pid > 0 {
		if o, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(pid)).Output(); err == nil {
			t.Logf("rss %s MB (pid %d)", strconv.Itoa(atoiOr(strings.TrimSpace(string(o)))/1024), pid)
		}
	}
	b, _ := json.MarshalIndent(rec, "", "  ")
	if err := os.WriteFile(out, append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Logf("launch %q", c.LaunchArgv())
	if ev := os.Getenv("KINHERD_TEST_LORA_EVAL"); ev != "" {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		bearer := "Bearer " + strings.TrimSpace(string(key))
		fwd := &httputil.ReverseProxy{Transport: client.Transport, Rewrite: func(r *httputil.ProxyRequest) {
			r.Out.URL.Scheme, r.Out.URL.Host = "http", host
			r.Out.Header.Set("Authorization", bearer) // the eval scripts send no key
		}}
		hs := &http.Server{Handler: fwd}
		go hs.Serve(ln)
		defer hs.Close()
		cmd := exec.Command("/bin/sh", "-c", ev)
		cmd.Env = append(os.Environ(), "KINHERD_EVAL_URL=http://"+ln.Addr().String()+"/v1")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			t.Errorf("eval: %v", err)
		}
	}
	if !rec.OK() {
		t.Fatalf("gates: %s", b)
	}
}

func atoiOr(s string) int { n, _ := strconv.Atoi(s); return n }
