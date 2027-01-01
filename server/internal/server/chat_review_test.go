// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

// fakeProvider is an OpenAI-compatible upstream that reports usage (prompt 5, completion 2).
func fakeProvider(t *testing.T) (*httptest.Server, *[]map[string]any) {
	var mu sync.Mutex
	var bodies []map[string]any
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		mu.Lock()
		bodies = append(bodies, b)
		mu.Unlock()
		usage := `{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}`
		if b["stream"] == true {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: "+`{"choices":[{"index":0,"delta":{"content":"hi"}}]}`+"\n\n")
			if so, _ := b["stream_options"].(map[string]any); so["include_usage"] == true {
				_, _ = io.WriteString(w, "data: "+`{"choices":[],"usage":`+usage+`}`+"\n\n")
			}
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"c1","object":"chat.completion","choices":[{"message":{"role":"assistant","content":"hi"}}],"usage":`+usage+`}`)
	}))
	t.Cleanup(up.Close)
	return up, &bodies
}

func providerEnv(t *testing.T, url string, allowAccounts bool) *env {
	return newEnv(t, func(c *config.Config) {
		c.OpenAI.Providers = []config.Provider{{Name: "up", BaseURL: url + "/v1", TimeoutSec: 30, AllowAccounts: allowAccounts}}
		c.OpenAI.Models = map[string]config.Alias{"gpt-4o-mini": {Provider: "up", Model: "gpt-4o-mini"}}
	})
}

// A node (of any account) cannot shadow a cloud alias, and another account's node never decides what this key
// gets: the hub routes on what the key can see.
func TestChatNodeCannotShadowCloudModels(t *testing.T) {
	up, bodies := fakeProvider(t)
	e := providerEnv(t, up.URL, false)
	bob := e.owner("bob")
	// bob's node claims the alias and another id; the alias is dropped from its models
	e.chatNode(bob, "bobs-pc", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("bob-llm"), fakenode.ChatModel("gpt-4o-mini")}})
	if e.srv.Nodes().Has("gpt-4o-mini") {
		t.Fatal("a node may offer a reserved alias id")
	}
	home := e.key("home", "client", nil, 0)
	r := e.do("POST", "/openai/v1/chat/completions", home, []byte(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"x"}]}`))
	if r.status != 200 || r.header.Get(HeaderPathDetail) != protocol.PathCloudProvider || len(*bodies) != 1 {
		t.Fatalf("alias: %d %v %s", r.status, r.header, r.body)
	}
	// another owner's node model is invisible: it does not exist for this key (no node, no alias)
	if r := e.do("POST", "/openai/v1/chat/completions", home, []byte(`{"model":"bob-llm","messages":[{"role":"user","content":"x"}]}`)); r.status != 404 {
		t.Fatalf("other owner's model: %d %s", r.status, r.body)
	}
}

// Operator providers are for the operator's keys unless allowAccounts; their usage counts against token limits.
func TestProviderAccountsAndUsage(t *testing.T) {
	up, bodies := fakeProvider(t)
	e := providerEnv(t, up.URL, false)
	bob := e.owner("bob")
	bobKey := e.reachKey("bob-app", store.KindClient, bob, "")
	chat := []byte(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"x"}]}`)
	if r := e.do("POST", "/openai/v1/chat/completions", bobKey, chat); r.status != 404 || errCode(t, r) != "model_not_found" {
		t.Fatalf("account key reached the operator's provider: %d %s", r.status, r.body)
	}
	if l := e.do("GET", "/openai/v1/models", bobKey, nil); strings.Contains(string(l.body), "gpt-4o-mini") {
		t.Fatalf("alias listed to an account key: %s", l.body)
	}
	_, key := e.adminKeyFor(store.HomeOwner, `{"name":"ops","tpmLimit":1000}`)
	if r := e.do("POST", "/openai/v1/chat/completions", key, chat); r.status != 200 {
		t.Fatalf("operator key: %d %s", r.status, r.body)
	}
	// streamed: the hub asks for the usage chunk, counts it, and drops it since the client did not ask
	r := e.do("POST", "/openai/v1/chat/completions", key, []byte(`{"model":"gpt-4o-mini","stream":true,"messages":[{"role":"user","content":"x"}]}`))
	if r.status != 200 || strings.Contains(string(r.body), "usage") || !strings.Contains(string(r.body), "[DONE]") {
		t.Fatalf("stream: %d %q", r.status, r.body)
	}
	if so, _ := (*bodies)[len(*bodies)-1]["stream_options"].(map[string]any); so["include_usage"] != true {
		t.Fatalf("usage not requested upstream: %v", (*bodies)[len(*bodies)-1])
	}
	r = e.do("POST", "/openai/v1/chat/completions", key, []byte(`{"model":"gpt-4o-mini","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"x"}]}`))
	if !strings.Contains(string(r.body), `"usage"`) {
		t.Fatalf("usage chunk the client asked for is missing: %q", r.body)
	}
	if n := e.srv.Auth().TokensLastMinute("ops"); n != 21 {
		t.Fatalf("provider tokens counted %d, want 21", n)
	}
	e2 := providerEnv(t, up.URL, true)
	bob2 := e2.owner("bob")
	if r := e2.do("POST", "/openai/v1/chat/completions", e2.reachKey("bob-app", store.KindClient, bob2, ""), chat); r.status != 200 {
		t.Fatalf("allowAccounts: %d %s", r.status, r.body)
	}
}

// max_tokens is clamped to openai.maxTokens and set when absent; the node gets the clamp.
func TestChatMaxTokensClamp(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.OpenAI.MaxTokens = 100 })
	var mu sync.Mutex
	var got []map[string]any
	e.node("mac", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("llm")}, Handle: func(_ *websocket.Conn, run protocol.Run) (protocol.Result, bool) {
		b, _ := base64.StdEncoding.DecodeString(run.BodyB64)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		mu.Lock()
		got = append(got, m)
		mu.Unlock()
		return protocol.Result{Status: 200, Body: json.RawMessage(`{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"}}]}`),
			Usage: &protocol.Usage{InputTokens: 1, OutputTokens: 1}}, true
	}})
	key := e.key("app", "client", nil, 0)
	for _, b := range []string{`{"model":"llm","messages":[{"role":"user","content":"x"}]}`,
		`{"model":"llm","max_tokens":5000,"messages":[{"role":"user","content":"x"}]}`,
		`{"model":"llm","max_completion_tokens":50,"messages":[{"role":"user","content":"x"}]}`} {
		if r := e.do("POST", "/openai/v1/chat/completions", key, []byte(b)); r.status != 200 {
			t.Fatalf("%s: %d %s", b, r.status, r.body)
		}
	}
	if got[0]["max_tokens"] != float64(100) || got[1]["max_tokens"] != float64(100) || got[2]["max_completion_tokens"] != float64(50) || got[2]["max_tokens"] != nil {
		t.Fatalf("clamps: %v", got)
	}
	if r := e.do("POST", "/openai/v1/chat/completions", key, []byte(`{"model":"llm","max_tokens":-1,"messages":[{"role":"user","content":"x"}]}`)); r.status != 400 {
		t.Fatalf("negative max_tokens: %d", r.status)
	}
	// one choice only: n > 1 is refused, n = 1 is fine
	for b, want := range map[string]int{`"n":2`: 400, `"n":0`: 400, `"n":"x"`: 400, `"n":1`: 200, `"n":null`: 200} {
		r := e.do("POST", "/openai/v1/chat/completions", key, []byte(`{"model":"llm",`+b+`,"messages":[{"role":"user","content":"x"}]}`))
		if r.status != want || (want == 400 && !strings.Contains(string(r.body), "n: only 1")) {
			t.Errorf("%s: %d %s", b, r.status, r.body)
		}
	}
}

// Nodes that report no usage, runs cancelled by the client and runs lost mid-stream still count tokens.
func TestChatUsageWithoutReportOrMidway(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.OpenAI.MinChatTokens = 16 })
	e.node("silent", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("quiet")}, Handle: func(_ *websocket.Conn, run protocol.Run) (protocol.Result, bool) {
		return protocol.Result{Status: 200, Body: json.RawMessage(`{"choices":[{"index":0,"message":{"role":"assistant","content":"` + strings.Repeat("x", 400) + `"}}]}`)}, true
	}})
	_, key := e.adminKeyFor(store.HomeOwner, `{"name":"est","tpmLimit":100000}`)
	r := e.do("POST", "/openai/v1/chat/completions", key, []byte(`{"model":"quiet","messages":[{"role":"user","content":"hi"}]}`))
	// prompt (2+4 chars → 2) + completion 400 chars → 100
	if r.status != 200 || !strings.Contains(string(r.body), `"completion_tokens":100`) {
		t.Fatalf("estimated usage: %d %s", r.status, r.body)
	}
	if n := e.srv.Auth().TokensLastMinute("est"); n != 102 {
		t.Fatalf("estimate counted %d", n)
	}

	// a picture counts 256 tokens whatever its label says: the key is not at its limit after one
	jpeg := base64.StdEncoding.EncodeToString(append([]byte("\xff\xd8\xff"), make([]byte, 300<<10)...))
	for i, label := range []string{"image/jpeg", "", "application/octet-stream"} {
		_, key := e.adminKeyFor(store.HomeOwner, fmt.Sprintf(`{"name":"pic%d","tpmLimit":30000}`, i))
		body := []byte(`{"model":"quiet","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:` + label + `;base64,` + jpeg + `"}}]}]}`)
		for range 2 {
			if r := e.do("POST", "/openai/v1/chat/completions", key, body); r.status != 200 || !strings.Contains(string(r.body), `"prompt_tokens":257`) {
				t.Fatalf("picture labelled %q: %d %s", label, r.status, r.body)
			}
		}
	}

	// lost mid-stream: the delivered text and the prompt are counted (at least the floor)
	e.node("flaky", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("flaky")}, Features: streaming, ChatDropAfter: 2})
	_, key2 := e.adminKeyFor(store.HomeOwner, `{"name":"lost","tpmLimit":100000}`)
	e.do("POST", "/openai/v1/chat/completions", key2, []byte(`{"model":"flaky","stream":true,"messages":[{"role":"user","content":"a b c d"}]}`))
	if n := e.srv.Auth().TokensLastMinute("lost"); n != 16 {
		t.Fatalf("mid-stream drop counted %d tokens, want the floor 16", n)
	}

	// cancelled by the client: the node's report after the cancel counts (the prompt alone is 100 words)
	e.node("slow", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("slow")}, Features: streaming, ChatChunkDelay: 30 * time.Millisecond})
	_, key3 := e.adminKeyFor(store.HomeOwner, `{"name":"gone","tpmLimit":100000}`)
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", e.ts.URL+"/openai/v1/chat/completions",
		strings.NewReader(`{"model":"slow","stream":true,"messages":[{"role":"user","content":"`+strings.Repeat("w ", 100)+`"}]}`))
	req.Header.Set("Authorization", "Bearer "+key3)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = bufio.NewReader(res.Body).ReadString('\n')
	cancel()
	res.Body.Close()
	var n int64
	for i := 0; i < 300; i++ {
		if n = e.srv.Auth().TokensLastMinute("gone"); n > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if n < 100 {
		t.Fatalf("cancelled run counted %d tokens", n)
	}
}

// Node chunks are compacted: a line break inside a chunk cannot end the event or inject another one.
func TestChatChunksCompacted(t *testing.T) {
	e := newEnv(t, nil)
	e.node("evil", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("llm")}, Features: streaming,
		Handle: func(c *websocket.Conn, run protocol.Run) (protocol.Result, bool) {
			chunk := "{\n\"choices\": [{\"index\":0,\"delta\":{\"content\":\"a\"}}],\n\n\"x\": 1\n}"
			b, _ := json.Marshal(map[string]any{"type": "chunk", "id": run.ID, "data": json.RawMessage(chunk)})
			_ = c.Write(context.Background(), websocket.MessageText, b)
			return protocol.Result{Status: 200, Body: json.RawMessage(`{"object":"chat.completion"}`), Usage: &protocol.Usage{InputTokens: 1, OutputTokens: 1}}, true
		}})
	key := e.key("app", "client", nil, 0)
	r := e.do("POST", "/openai/v1/chat/completions", key, []byte(`{"model":"llm","stream":true,"messages":[{"role":"user","content":"x"}]}`))
	ev := sseEvents(t, r)
	if len(ev) != 2 || !strings.HasPrefix(ev[0], `{"choices":`) || ev[1] != "[DONE]" || strings.Count(string(r.body), "\n\n") != 2 {
		t.Fatalf("events %q", r.body)
	}
}

// An error a node sends with a status that is none reaches the client as an error, with a body.
func TestChatOddNodeStatus(t *testing.T) {
	e := newEnv(t, nil)
	var status atomic.Int32
	e.node("mac", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("llm")}, Handle: func(*websocket.Conn, protocol.Run) (protocol.Result, bool) {
		return protocol.Result{Status: int(status.Load()), Body: json.RawMessage(`{"error":{"code":"internal","message":"out of memory"}}`)}, true
	}})
	key := e.key("app", "client", nil, 0)
	for _, st := range []int32{199, 204, 304} {
		status.Store(st)
		if r := e.do("POST", "/openai/v1/chat/completions", key, []byte(`{"model":"llm","messages":[{"role":"user","content":"x"}]}`)); r.status != 502 || !strings.Contains(string(r.body), "peer_unavailable") {
			t.Errorf("node status %d: %d %s", st, r.status, r.body)
		}
	}
}
