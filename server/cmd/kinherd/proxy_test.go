// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/coder/websocket"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/jsonobj"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/server"
	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/sealing"
)

// hostedHub is a hub in hosted mode: it takes sealed requests only.
type hostedHub struct {
	t    *testing.T
	url  string
	srv  *server.Server
	st   *store.Store
	pep  string
	pins []string // -pin flags for its nodes
	mu   sync.Mutex
	runs []protocol.Run // what the hub sent to the nodes
}

func newHostedHub(t *testing.T, mut func(*config.Config)) *hostedHub {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	h := config.HostedDefaults()
	cfg.Name, cfg.AdminKey, cfg.KeyPepper, cfg.DataDir = "cell", "admin-0123456789abcdef0123456789abcdef", "pep", dir
	cfg.Hosted, cfg.LAN, cfg.Market.Enabled, cfg.Audit = true, h.LAN, false, h.Audit
	if mut != nil {
		mut(&cfg)
	}
	st, err := store.Open(filepath.Join(dir, "hub.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(cfg, st, server.Build{Version: "t", Commit: "t"})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() { srv.Drain(); ts.Close(); st.Close() })
	return &hostedHub{t: t, url: ts.URL, srv: srv, st: st, pep: cfg.KeyPepper}
}

func (h *hostedHub) key(name, kind string) string {
	h.t.Helper()
	_, secret, err := h.st.CreateKey(h.pep, store.NewKey{Name: name, Kind: kind})
	if err != nil {
		h.t.Fatal(err)
	}
	return secret
}

func (h *hostedHub) node(name string, o fakenode.Options) {
	h.t.Helper()
	o.HubURL, o.Token = h.url, h.key(name, "node")
	o.JobKey, _ = ecdh.X25519().GenerateKey(rand.Reader)
	_, o.DeviceKey, _ = ed25519.GenerateKey(rand.Reader)
	o.Models = []protocol.Model{fakenode.ChatModel("llm"), {ID: "text", Version: "1", Task: "text-embedding", State: "loaded"},
		{ID: "image", Version: "1", Task: "image-embedding", State: "loaded"}}
	o.Seen = func(r protocol.Run) { h.mu.Lock(); h.runs = append(h.runs, r); h.mu.Unlock() }
	ctx, cancel := context.WithCancel(context.Background())
	h.t.Cleanup(cancel)
	go func() { _ = fakenode.Run(ctx, o) }()
	for i := 0; h.srv.Nodes().JobKey(name) == nil; i++ {
		if i > 500 {
			h.t.Fatalf("%s never proved its job key", name)
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.pins = append(h.pins, "-pin", name+"="+sealing.Short(h.srv.Nodes().JobKey(name).Fingerprint()))
}

type syncOut struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncOut) Write(b []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(b) }
func (s *syncOut) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

var baseURL = regexp.MustCompile(`http://127\.0\.0\.1:\d+/openai/v1`)

// startProxy runs kinherd proxy until the test ends and returns its base URL.
func startProxy(t *testing.T, hub, key string, args ...string) (string, *syncOut) {
	t.Helper()
	t.Setenv("AIGW_HUB", hub)
	t.Setenv("AIGW_KEY", key)
	t.Setenv("AIGW_KEY_FILE", "")
	ctx, cancel := context.WithCancel(context.Background())
	out, done := &syncOut{}, make(chan error, 1)
	go func() { done <- runProxy(ctx, append([]string{"-port", "0"}, args...), out, out) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("proxy: %v", err)
		}
	})
	for i := 0; i < 500; i++ {
		if u := baseURL.FindString(out.String()); u != "" {
			return u, out
		}
		select {
		case err := <-done:
			done <- nil
			t.Fatalf("proxy ended: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	t.Fatalf("no address: %s", out)
	return "", nil
}

// ask sends one request as the OpenAI SDKs do; header pairs follow, Host included.
func ask(t *testing.T, method, url, body string, header ...string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer any")
	if method == "POST" {
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i < len(header); i += 2 {
		if header[i] == "Host" {
			req.Host = header[i+1]
		} else {
			req.Header.Set(header[i], header[i+1])
		}
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res, string(b)
}

const hello = `{"model":"llm","messages":[{"role":"user","content":"my secret"}]`

func TestProxyServesAHostedHub(t *testing.T) {
	h := newHostedHub(t, nil)
	h.node("phone", fakenode.Options{})
	key := h.key("laptop", "client")
	base, out := startProxy(t, h.url, key, h.pins...)

	if res, body := ask(t, "GET", base+"/models", ""); res.StatusCode != 200 || !strings.Contains(body, `"object":"list"`) || !strings.Contains(body, `"id":"llm"`) || !strings.Contains(body, `"task":"chat"`) {
		t.Errorf("models: %d %s", res.StatusCode, body)
	}

	type choice struct {
		Index   int
		Message *struct{ Role, Content string }
		Delta   *struct {
			Role, Content string
			ToolCalls     []struct {
				Index    *int
				Function struct{ Name string }
			} `json:"tool_calls"`
		}
		FinishReason string `json:"finish_reason"`
	}
	type answer struct {
		ID, Object, Model string
		Choices           []choice
		Usage             *struct {
			Total int `json:"total_tokens"`
		}
	}
	var a answer
	res, body := ask(t, "POST", base+"/chat/completions", hello+`}`)
	if json.Unmarshal([]byte(body), &a) != nil || res.StatusCode != 200 || a.Object != "chat.completion" || a.Model != "llm" || len(a.Choices) != 1 ||
		a.Choices[0].Message.Content != "echo: my secret" || a.Usage == nil || a.Usage.Total == 0 {
		t.Errorf("chat: %d %s", res.StatusCode, body)
	}
	if strings.Contains(body, "servedBy") {
		t.Errorf("chat: not OpenAI's shape: %s", body)
	}

	for more, want := range map[string]struct {
		text, tool, finish string
		usage              bool
	}{
		``: {text: "echo: my secret", finish: "stop"},
		`,"stream_options":{"include_usage":true}`:                  {text: "echo: my secret", finish: "stop", usage: true},
		`,"tools":[{"type":"function","function":{"name":"find"}}]`: {tool: "find", finish: "tool_calls"},
	} {
		res, body := ask(t, "POST", base+"/chat/completions", hello+`,"stream":true`+more+`}`)
		events := strings.Split(strings.TrimSpace(body), "\n\n")
		if res.Header.Get("Content-Type") != "text/event-stream" || len(events) != 2 || events[1] != "data: [DONE]" {
			t.Fatalf("stream %s: %s %q", more, res.Header, body)
		}
		var a answer
		if err := json.Unmarshal([]byte(strings.TrimPrefix(events[0], "data: ")), &a); err != nil || a.Object != "chat.completion.chunk" || len(a.Choices) != 1 || a.Choices[0].Delta == nil {
			t.Fatalf("stream %s: %v %s", more, err, body)
		}
		c := a.Choices[0]
		if c.Message != nil || c.Delta.Role != "assistant" || c.Delta.Content != want.text || c.FinishReason != want.finish || (a.Usage != nil) != want.usage {
			t.Errorf("stream %s: %s", more, body)
		}
		if want.tool != "" && (len(c.Delta.ToolCalls) != 1 || c.Delta.ToolCalls[0].Index == nil || c.Delta.ToolCalls[0].Function.Name != want.tool) {
			t.Errorf("stream %s: tool calls: %s", more, body)
		}
	}

	picture := "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("a picture"))
	for input, want := range map[string][]string{
		`"text","input":"one"`:                     {"one"},
		`"text","input":["one","two","3","4","5"]`: {"one", "two", "3", "4", "5"},
		`"image","input":["` + picture + `",{"type":"image_url","image_url":{"url":"` + picture + `"}},{"type":"image_url","image_url":"` + picture + `"}]`: {"a picture", "a picture", "a picture"},
	} {
		for _, format := range []string{"float", "base64"} {
			res, body := ask(t, "POST", base+"/embeddings", `{"model":`+input+`,"encoding_format":"`+format+`"}`)
			var out struct {
				Object string
				Data   []struct {
					Index     int
					Embedding json.RawMessage
				}
			}
			if json.Unmarshal([]byte(body), &out) != nil || res.StatusCode != 200 || out.Object != "list" || len(out.Data) != len(want) {
				t.Errorf("embeddings %s %s: %d %s", input, format, res.StatusCode, body)
				continue
			}
			for i, d := range out.Data {
				var got []float64
				if format == "base64" {
					var b []byte
					_ = json.Unmarshal(d.Embedding, &b)
					for ; len(b) >= 4; b = b[4:] {
						got = append(got, float64(math.Float32frombits(binary.LittleEndian.Uint32(b))))
					}
				} else {
					_ = json.Unmarshal(d.Embedding, &got)
				}
				w := fakenode.Embedding([]byte(want[i]), 8)
				if d.Index != i || len(got) != 8 || math.Abs(got[0]-w[0]) > 1e-6 || math.Abs(got[7]-w[7]) > 1e-6 {
					t.Errorf("embeddings %s %s [%d]: %v, want %v", input, format, i, got, w)
				}
			}
		}
	}

	// What an app gets wrong, and what this proxy does not offer.
	for _, c := range []struct {
		method, path, body string
		status             int
		text               string
	}{
		{"POST", "/responses", `{}`, 404, "/chat/completions"},
		{"GET", "/chat/completions", ``, 405, "POST"},
		{"POST", "/chat/completions", `[]`, 400, `"body must be a JSON object: not a JSON object"`},
		{"POST", "/chat/completions", `{"model":"llm"} x`, 400, `"body must be a JSON object: one JSON object only"`},
		{"POST", "/embeddings", `{"model":"text"` + strings.Repeat(`,"a":1`, jsonobj.MaxFields) + `}`, 400, `"body must be a JSON object: at most 10000 fields"`},
		{"POST", "/chat/completions", `{}`, 400, "model"},
		{"POST", "/chat/completions", `{"model":"nope","messages":[]}`, 404, "model_not_found"},
		{"POST", "/chat/completions", `{"model":"llm","messages":[]}`, 400, "messages"}, // the device's own words, sealed on the way
		{"POST", "/embeddings", `{"model":"text","input":[[1,2]]}`, 400, "token arrays"},
		{"POST", "/embeddings", `{"model":"text","input":[]}`, 400, "input"},
		{"POST", "/embeddings", `{"model":"text"}`, 400, "input"},
		{"POST", "/embeddings", `{"model":"image","input":["` + picture + `","text"]}`, 400, "input[1] needs a model for text-embedding"},
		{"POST", "/embeddings", `{"model":"image","input":[{"type":"image_url","image_url":{"url":"https://x.example/a.png"}}]}`, 400, "inline"},
		{"POST", "/embeddings", `{"model":"text","input":"x","dimensions":3}`, 400, "8-dimensional"},
	} {
		if res, body := ask(t, c.method, base+c.path, c.body); res.StatusCode != c.status || !strings.Contains(body, c.text) || !strings.Contains(body, `"type":"`) {
			t.Errorf("%s %s %.100s: %d %s", c.method, c.path, c.body, res.StatusCode, body)
		}
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.runs) < 20 {
		t.Errorf("only %d runs", len(h.runs))
	}
	for _, r := range h.runs {
		if b, _ := base64.StdEncoding.DecodeString(r.BodyB64); !sealing.IsContentType(r.ContentType) || strings.Contains(string(b), "secret") {
			t.Errorf("the hub relayed a readable body: %s", r.ContentType)
		}
	}
	if s := out.String(); strings.Contains(s, key) || strings.Contains(s, "secret") || !strings.Contains(s, `pinned      "phone" `) {
		t.Errorf("output: %s", s)
	}
}

func TestProxyBodyThatDoesNotArrive(t *testing.T) {
	p := &proxy{hosts: []string{"127.0.0.1:1"}}
	req := httptest.NewRequest("POST", "http://127.0.0.1:1/openai/v1/chat/completions", iotest.ErrReader(io.ErrUnexpectedEOF))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	p.ServeHTTP(w, req)
	if w.Code != 400 || !strings.Contains(w.Body.String(), `"could not read the body"`) {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

func TestProxyRefusesWebPages(t *testing.T) {
	var calls atomic.Int32
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); fmt.Fprint(w, `{"models":[]}`) }))
	defer hub.Close()
	base, _ := startProxy(t, hub.URL, "k", "-pin", "a="+strings.Repeat("0", 20))
	port := regexp.MustCompile(`\d+/`).FindString(base)
	port = strings.TrimSuffix(port, "/")
	for _, c := range []struct {
		name   string
		header []string
		status int
	}{
		{"a name that resolves to 127.0.0.1", []string{"Host", "evil.example:" + port}, 403},
		{"no port", []string{"Host", "127.0.0.1"}, 403},
		{"another port", []string{"Host", "localhost:1"}, 403},
		{"a page", []string{"Origin", "https://evil.example"}, 403},
		{"a local page", []string{"Origin", "http://localhost:" + port}, 403},
		{"a file", []string{"Origin", "null"}, 403},
		{"a page's picture", []string{"Sec-Fetch-Site", "cross-site"}, 403},
		{"a program", nil, 200},
		{"by name", []string{"Host", "LocalHost:" + port}, 200},
		{"typed into the browser", []string{"Sec-Fetch-Site", "none"}, 200},
	} {
		calls.Store(0)
		if res, body := ask(t, "GET", base+"/models", "", c.header...); res.StatusCode != c.status || (calls.Load() > 0) != (c.status == 200) || res.Header.Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("%s: %d %s, hub calls %d", c.name, res.StatusCode, body, calls.Load())
		}
	}
	calls.Store(0)
	for _, ct := range []string{"text/plain", "", "application/x-www-form-urlencoded", "text/plain; application/json"} {
		if res, _ := ask(t, "POST", base+"/chat/completions", hello+"}", "Content-Type", ct); res.StatusCode != 415 || calls.Load() != 0 {
			t.Errorf("Content-Type %q: %d, hub calls %d", ct, res.StatusCode, calls.Load())
		}
	}
}

// The first device cannot open sealed chat: the second answers. Only pinned devices are asked.
func TestProxyAsksTheNextDevice(t *testing.T) {
	h := newHostedHub(t, nil)
	var refused atomic.Int32
	cannot := func(*websocket.Conn, protocol.Run) (protocol.Result, bool) {
		refused.Add(1)
		return protocol.Result{Status: 415, Body: json.RawMessage(`{"error":{"code":"unsupported_media_type","message":"no sealed chat"}}`)}, true
	}
	h.node("computer", fakenode.Options{Handle: cannot})
	onlyComputer := h.pins
	h.node("phone", fakenode.Options{})
	key := h.key("laptop", "client")
	base, _ := startProxy(t, h.url, key, h.pins...)
	for range 5 { // the hub's order may put the phone first
		if res, body := ask(t, "POST", base+"/chat/completions", hello+`}`); res.StatusCode != 200 || !strings.Contains(body, "echo: my secret") {
			t.Fatalf("two devices: %d %s", res.StatusCode, body)
		}
	}
	if refused.Load() == 0 {
		t.Error("the computer was never asked")
	}
	base, _ = startProxy(t, h.url, key, onlyComputer...)
	if res, body := ask(t, "POST", base+"/chat/completions", hello+`}`); res.StatusCode != 415 || !strings.Contains(body, "no sealed chat") {
		t.Errorf("only the computer pinned: %d %s", res.StatusCode, body)
	}
}

// A batch may hold more inputs than the hub takes sealed requests in a second.
func TestProxyWaitsForTheHubsPace(t *testing.T) {
	h := newHostedHub(t, func(c *config.Config) { c.Sealing.RatePerSec = 4 })
	h.node("phone", fakenode.Options{})
	base, _ := startProxy(t, h.url, h.key("laptop", "client"), h.pins...)
	if res, body := ask(t, "POST", base+"/embeddings", `{"model":"text","input":["1","2","3","4","5","6"]}`); res.StatusCode != 200 {
		t.Errorf("%d %s", res.StatusCode, body)
	}
}

// oneDevice is a hub that names one device with a valid key and answers every run with run.
func oneDevice(t *testing.T, run http.HandlerFunc) (url, pin string) {
	job, _ := ecdh.X25519().GenerateKey(rand.Reader)
	return deviceWith(t, job, run)
}

// sealedDevice is oneDevice with a device that seals the next of answers to each run, and the last one from then on.
func sealedDevice(t *testing.T, answers ...string) (url, pin string) {
	job, _ := ecdh.X25519().GenerateKey(rand.Reader)
	return deviceWith(t, job, func(w http.ResponseWriter, r *http.Request) {
		env, _ := io.ReadAll(r.Body)
		req, err := sealing.OpenRequest(sealing.SingleKey{Priv: job}, sealing.Binding{Node: "phone", Model: "llm"}, env)
		if err != nil {
			t.Error(err)
			return
		}
		sealed, _ := req.SealResponse("application/json", []byte(answers[0]))
		answers = answers[min(1, len(answers)-1):]
		_ = json.NewEncoder(w).Encode(map[string]any{"sealed": sealed})
	})
}

func deviceWith(t *testing.T, job *ecdh.PrivateKey, run http.HandlerFunc) (url, pin string) {
	_, dev, _ := ed25519.GenerateKey(rand.Reader)
	k := sealing.SignEd25519(job.PublicKey(), dev, time.Now(), time.Now().Add(time.Hour))
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]any{"node": "phone", "jobKey": k}},
				"models": []proxyModel{{ID: "llm", Task: "chat"}, {ID: "text", Task: "text-embedding"}}})
			return
		}
		run(w, r)
	}))
	t.Cleanup(hub.Close)
	return hub.URL, "phone=" + k.Fingerprint()
}

// An error that may come after the run is passed on, never repeated, and the app's SDK is told not to repeat it where
// the outcome is unknown.
func TestProxyRepeatsNothingThatMayHaveRun(t *testing.T) {
	for _, c := range []struct {
		name        string
		run         http.HandlerFunc
		status      int
		code, retry string
		retryAfter  string
	}{
		{"no answer", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, 502, "outcome_unknown", "false", ""},
		{"a page of a reverse proxy", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(524); fmt.Fprint(w, "<html>") }, 502, "outcome_unknown", "false", ""},
		{"an unsealed success", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{"choices":[]}`) }, 502, "sealed_invalid", "false", ""},
		{"a redirect", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/elsewhere", 307) }, 502, "outcome_unknown", "false", ""},
		{"device lost", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(502)
			fmt.Fprint(w, `{"error":{"code":"peer_unavailable","message":"gone"}}`)
		}, 502, "peer_unavailable", "", ""},
		{"quota", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(429)
			fmt.Fprint(w, `{"error":{"code":"quota_exceeded","message":"enough"}}`)
		}, 429, "quota_exceeded", "", "60"},
	} {
		var runs atomic.Int32
		hub, pin := oneDevice(t, func(w http.ResponseWriter, r *http.Request) { runs.Add(1); c.run(w, r) })
		base, _ := startProxy(t, hub, "k", "-pin", pin)
		for _, call := range [][2]string{{"/chat/completions", hello + `}`}, {"/embeddings", `{"model":"text","input":"x"}`}} {
			runs.Store(0)
			res, body := ask(t, "POST", base+call[0], call[1])
			if runs.Load() != 1 || res.StatusCode != c.status || !strings.Contains(body, `"code":"`+c.code+`"`) || res.Header.Get("X-Should-Retry") != c.retry || res.Header.Get("Retry-After") != c.retryAfter {
				t.Errorf("%s %s: %d runs, %d %s %v", c.name, call[0], runs.Load(), res.StatusCode, body, res.Header)
			}
		}
	}
}

// An answer that cannot be turned into a stream is an error of the device, and the app's SDK is told not to run it again.
func TestProxyUnreadableAnswer(t *testing.T) {
	for _, answer := range []string{
		`[]`,
		`{"choices":[null]}`,
		`{"choices":[{"index":0,"message":null}]}`,
		`{"choices":[{"index":0,"message":{"role":"assistant","tool_calls":[null]}}]}`,
		`{"choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"a"},null]}}]}`,
	} {
		hub, pin := sealedDevice(t, answer)
		base, _ := startProxy(t, hub, "k", "-pin", pin)
		res, body := ask(t, "POST", base+"/chat/completions", hello+`,"stream":true}`)
		if res.StatusCode != 502 || !strings.Contains(body, "no readable answer") || res.Header.Get("X-Should-Retry") != "false" {
			t.Errorf("%s: %d %s %v", answer, res.StatusCode, body, res.Header)
		}
	}
}

// A model that stops doing what it did is found out once: then the hub is asked again.
func TestProxyAsksForTheTaskAgain(t *testing.T) {
	device, pin := sealedDevice(t, `{"choices":[{"index":0,"message":{"role":"assistant","content":"hi"}}]}`, `{"output":{"labels":[]}}`)
	to, _ := url.Parse(device)
	pass := httputil.NewSingleHostReverseProxy(to)
	task, runs := "chat", 0
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{"models": []proxyModel{{ID: "llm", Task: task}}})
			return
		}
		if r.Method == "POST" {
			runs++
		}
		pass.ServeHTTP(w, r)
	}))
	defer hub.Close()
	base, _ := startProxy(t, hub.URL, "k", "-pin", pin)
	for i, c := range []struct {
		status int
		text   string
		runs   int
	}{
		{200, `"hi"`, 1},
		{400, "model llm does not answer chats", 2},
		{400, "nothing was sent: model llm is for image-classification", 2},
	} {
		if res, body := ask(t, "POST", base+"/chat/completions", hello+"}"); res.StatusCode != c.status || !strings.Contains(body, c.text) || runs != c.runs {
			t.Errorf("request %d: %d %s, %d runs", i, res.StatusCode, body, runs)
		}
		task = "image-classification"
	}
}

// What counts is the task of the device the request would go to. A hub that does not name it for each device names that of
// the first one: when this is another device, the request is sent.
func TestProxyAsksForTheTaskOfTheDevice(t *testing.T) {
	key := func() *sealing.JobKey {
		job, _ := ecdh.X25519().GenerateKey(rand.Reader)
		_, dev, _ := ed25519.GenerateKey(rand.Reader)
		return sealing.SignEd25519(job.PublicKey(), dev, time.Now(), time.Now().Add(time.Hour))
	}
	mine, other := key(), key()
	var tasks [2]any // of mine and other in the list of keys; nil: not named
	var model proxyModel
	var runs atomic.Int32
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"models": []proxyModel{model}})
		case "/v1/sealing/keys":
			keys := []map[string]any{{"node": "other", "jobKey": other}, {"node": "mine", "jobKey": mine}}
			for i, task := range tasks {
				if task != nil {
					keys[1-i]["task"] = task
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": keys})
		default:
			runs.Add(1)
			w.WriteHeader(503)
			fmt.Fprint(w, `{"error":{"code":"unavailable","message":"it was sent"}}`)
		}
	}))
	defer hub.Close()
	pinned := []string{"-pin", "a-name-of-mine=" + mine.Fingerprint()}
	both := []string{"other", "mine"}
	for i, c := range []struct {
		args  []string
		tasks [2]any
		model proxyModel
		sent  bool
	}{
		{pinned, [2]any{"chat", "image-classification"}, proxyModel{"llm", "image-classification", both}, true},
		{pinned, [2]any{"image-classification", "chat"}, proxyModel{"llm", "chat", both}, false},
		{pinned, [2]any{"", "chat"}, proxyModel{"llm", "chat", both}, false},
		{pinned, [2]any{}, proxyModel{"llm", "image-classification", both}, true},
		{pinned, [2]any{}, proxyModel{"llm", "image-classification", []string{"mine", "other"}}, false},
		{pinned, [2]any{}, proxyModel{"llm", "image-classification", []string{"another name of mine"}}, false},
		{[]string{"-trust-first-use"}, [2]any{"image-classification", "chat"}, proxyModel{}, true},
		{[]string{"-trust-first-use"}, [2]any{"chat", "image-classification"}, proxyModel{}, false},
	} {
		tasks, model = c.tasks, c.model
		runs.Store(0)
		base, _ := startProxy(t, hub.URL, "k", c.args...)
		want, status, n := "nothing was sent: model llm is for ", 400, int32(0)
		if c.sent {
			want, status, n = "it was sent", 503, 1
		}
		if res, body := ask(t, "POST", base+"/chat/completions", hello+"}"); res.StatusCode != status || !strings.Contains(body, want) || runs.Load() != n {
			t.Errorf("case %d: %d %s, %d runs", i, res.StatusCode, body, runs.Load())
		}
	}
}

// A page of a reverse proxy in front of the hub is not passed on, and the app learns when to come back.
func TestProxyHubNotReached(t *testing.T) {
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(502)
		fmt.Fprint(w, "<html>"+strings.Repeat("a page", 500))
	}))
	defer hub.Close()
	base, _ := startProxy(t, hub.URL, "k", "-pin", "a="+strings.Repeat("0", 20))
	for _, c := range [][3]string{{"GET", "/models", ""}, {"POST", "/chat/completions", hello + "}"}, {"POST", "/embeddings", `{"model":"text","input":"x"}`}} {
		if res, body := ask(t, c[0], base+c[1], c[2]); res.StatusCode != 502 || !strings.Contains(body, "the hub's address answered 502") || strings.Contains(body, "a page") || res.Header.Get("Retry-After") != "7" {
			t.Errorf("%s: %d %.300s, Retry-After %q", c[1], res.StatusCode, body, res.Header.Get("Retry-After"))
		}
	}
}

// When no device takes the request now, the app gets the hub's code and learns when to come back.
func TestProxyKeyListSaysLater(t *testing.T) {
	for code, wait := range map[string]string{"busy": "1", "rate_limited": "540"} {
		hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/models":
				_ = json.NewEncoder(w).Encode(map[string]any{"models": []proxyModel{{"llm", "chat", []string{"a"}}, {"text", "text-embedding", []string{"a"}}}})
			case "/v1/sealing/keys":
				w.Header().Set("Retry-After", wait)
				w.WriteHeader(429)
				fmt.Fprintf(w, `{"error":{"code":"%s","message":"no device now"}}`, code)
			default:
				t.Errorf("asked for %s", r.URL.Path)
			}
		}))
		defer hub.Close()
		base, _ := startProxy(t, hub.URL, "k", "-pin", "a="+strings.Repeat("0", 20))
		for _, c := range [][2]string{{"/chat/completions", hello + "}"}, {"/embeddings", `{"model":"text","input":"x"}`}} {
			if res, body := ask(t, "POST", base+c[0], c[1]); res.StatusCode != 429 || !strings.Contains(body, `"code":"`+code+`"`) ||
				!strings.Contains(body, "no device now") || res.Header.Get("Retry-After") != wait || res.Header.Get("X-Should-Retry") != "" {
				t.Errorf("%s: %d %s %v", c[0], res.StatusCode, body, res.Header)
			}
		}
	}
}

// An app that leaves ends the run at the hub too.
func TestProxyEndsWithTheApp(t *testing.T) {
	begun, ended := make(chan bool), make(chan bool)
	hub, pin := oneDevice(t, func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		begun <- true
		<-r.Context().Done()
		ended <- true
	})
	base, _ := startProxy(t, hub, "k", "-pin", pin)
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", base+"/chat/completions", strings.NewReader(hello+"}"))
	req.Header.Set("Content-Type", "application/json")
	go func() { <-begun; cancel() }()
	if res, err := http.DefaultClient.Do(req); err == nil {
		res.Body.Close()
		t.Fatal("answered")
	}
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Error("the hub still runs it")
	}
}

func TestProxyPins(t *testing.T) {
	h := newHostedHub(t, nil)
	h.node("phone", fakenode.Options{})
	key := h.key("laptop", "client")

	// Without a pin nothing is served; the error holds the flag to pin with.
	t.Setenv("AIGW_HUB", h.url)
	t.Setenv("AIGW_KEY", key)
	t.Setenv("AIGW_KEY_FILE", "")
	flag := fmt.Sprintf("  -pin %q\n", h.pins[1])
	if out, err := aigw(t, "proxy", "-port", "0"); err == nil || !strings.Contains(err.Error(), flag) || strings.Count(err.Error(), "  -pin ") != 1 || !strings.Contains(err.Error(), "read your requests") ||
		!strings.Contains(err.Error(), "Your own device: compare") || !strings.Contains(err.Error(), "A stranger's device: you cannot check") || out != "" {
		t.Errorf("no pin: %v %s, want %s", err, out, flag)
	}

	// Another device under the pinned name is refused before anything is sent.
	base, _ := startProxy(t, h.url, key, "-pin", "phone="+strings.Repeat("0", 20))
	if res, body := ask(t, "POST", base+"/chat/completions", hello+`}`); res.StatusCode != 403 || !strings.Contains(body, "no_trusted_device") || !strings.Contains(body, "is not the pinned") || res.Header.Get("X-Should-Retry") != "false" {
		t.Errorf("wrong pin: %d %s", res.StatusCode, body)
	}
	h.mu.Lock()
	if len(h.runs) != 0 {
		t.Errorf("%d runs", len(h.runs))
	}
	h.mu.Unlock()

	base, out := startProxy(t, h.url, key, "-trust-first-use")
	for range 2 {
		if res, body := ask(t, "POST", base+"/chat/completions", hello+`}`); res.StatusCode != 200 {
			t.Errorf("trust on first use: %d %s", res.StatusCode, body)
		}
	}
	if s := out.String(); !strings.Contains(s, "no pin ") || strings.Count(s, strings.TrimSpace(flag)) != 1 {
		t.Errorf("trust on first use: %s", s)
	}
}

// The hub may refuse the key list of one model, such as one the key cannot pay for: the devices of the others are named.
func TestProxyNamesDevicesThoughAModelIsRefused(t *testing.T) {
	job, _ := ecdh.X25519().GenerateKey(rand.Reader)
	_, dev, _ := ed25519.GenerateKey(rand.Reader)
	k := sealing.SignEd25519(job.PublicKey(), dev, time.Now(), time.Now().Add(time.Hour))
	models := `{"models":[{"id":"gone"},{"id":"theirs"},{"id":"mine"}]}`
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("model") {
		case "":
			fmt.Fprint(w, models)
		case "mine":
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]any{"node": "phone", "jobKey": k}}})
		case "theirs":
			w.WriteHeader(402)
			fmt.Fprint(w, `{"error":{"code":"insufficient_credits","message":"too little"}}`)
		default:
			w.WriteHeader(404)
			fmt.Fprint(w, `{"error":{"code":"model_not_found","message":"no such model"}}`)
		}
	}))
	defer hub.Close()
	t.Setenv("AIGW_KEY", "k")
	t.Setenv("AIGW_KEY_FILE", "")
	flag := fmt.Sprintf("  -pin %q\n", "phone="+sealing.Short(k.Fingerprint()))
	if _, err := aigw(t, "proxy", "-hub", hub.URL); err == nil || !strings.Contains(err.Error(), flag) {
		t.Errorf("one model of three is mine: %v, want %s", err, flag)
	}
	models = `{"models":[{"id":"theirs"}]}`
	if _, err := aigw(t, "proxy", "-hub", hub.URL); err == nil || !strings.Contains(err.Error(), "insufficient_credits") {
		t.Errorf("no device, and the hub says why: %v", err)
	}
}

// The list of a start without a pin is made to be copied into a shell, and the hub is not trusted yet: a name that could
// be a command there is not offered. A hub that does not answer the question for the keys ends the start.
func TestProxyListsOnlyPlainNames(t *testing.T) {
	job, _ := ecdh.X25519().GenerateKey(rand.Reader)
	_, dev, _ := ed25519.GenerateKey(rand.Reader)
	k := sealing.SignEd25519(job.PublicKey(), dev, time.Now(), time.Now().Add(time.Hour))
	names, silent := []string{"phone.2_a-B", "$(touch x)", "a\"; touch x; \"", "a`x`", ""}, false
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("model") == "" {
			fmt.Fprint(w, `{"models":[{"id":"m"}]}`)
			return
		}
		if silent {
			<-r.Context().Done()
			return
		}
		keys := []any{}
		for _, n := range names {
			keys = append(keys, map[string]any{"node": n, "jobKey": k})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": keys})
	}))
	defer hub.Close()
	p := &proxy{http: &http.Client{Timeout: 300 * time.Millisecond}, client: &sealing.Client{Hub: hub.URL, Key: "k"}}
	err := p.noPin(t.Context())
	if flag := fmt.Sprintf("  -pin %q\n", "phone.2_a-B="+sealing.Short(k.Fingerprint())); !strings.Contains(err.Error(), flag) || strings.Count(err.Error(), "  -pin ") != 1 || strings.Contains(err.Error(), "touch") {
		t.Errorf("five names, one of them plain: %v", err)
	}
	names = names[1:2]
	if err := p.noPin(t.Context()); strings.Contains(err.Error(), "  -pin ") || !strings.Contains(err.Error(), "only letters") {
		t.Errorf("no plain name: %v", err)
	}
	silent = true
	if err := p.noPin(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a hub that does not answer: %v", err)
	}
}

func TestProxyArguments(t *testing.T) {
	t.Setenv("AIGW_HUB", "")
	t.Setenv("AIGW_KEY", "")
	t.Setenv("AIGW_KEY_FILE", "")
	pin := "a=" + strings.Repeat("0", 20)
	for want, args := range map[string][]string{
		"no client key":   {"-pin", pin},
		"clear text":      {"-hub", "http://hub.example.com", "-pin", pin},
		"not both":        {"-pin", pin, "-trust-first-use"},
		"at least 20 hex": {"-pin", "a=7c1e"},
		"want NAME=":      {"-pin", strings.Repeat("0", 20)},
		"pinned twice":    {"-pin", pin, "-pin", pin},
		"unexpected":      {"-pin", pin, "x"},
		"no such file":    {"-pin", pin, "-key-file", filepath.Join(t.TempDir(), "none")},
	} {
		if out, err := aigw(t, append([]string{"proxy"}, args...)...); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: %v %s", args, err, out)
		}
	}

	// A hub's address that redirects gets no key at the second address.
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("the redirect was followed") }))
	defer other.Close()
	file := filepath.Join(t.TempDir(), "key")
	_ = os.WriteFile(file, []byte("the-key\n"), 0o600)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer the-key" {
			t.Errorf("key %q", r.Header.Get("Authorization"))
		}
		http.Redirect(w, r, other.URL+r.URL.Path, 307)
	}))
	defer hub.Close()
	if _, err := aigw(t, "proxy", "-hub", hub.URL, "-key-file", file); err == nil || !strings.Contains(err.Error(), "redirects to") {
		t.Errorf("redirect: %v", err)
	}
	base, _ := startProxy(t, hub.URL, "the-key", "-pin", pin)
	for _, c := range [][3]string{{"GET", "/models", ""}, {"POST", "/chat/completions", hello + "}"}} {
		if res, body := ask(t, c[0], base+c[1], c[2]); res.StatusCode < 500 || !strings.Contains(body, "redirect") {
			t.Errorf("%s: %d %s", c[1], res.StatusCode, body)
		}
	}

	if out, err := aigw(t, "help", "proxy"); err != nil || !strings.Contains(out, "-pin NAME=FINGERPRINT…") || !strings.Contains(out, "-trust-first-use") {
		t.Errorf("help: %v %s", err, out)
	}
}
