// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"

	"github.com/coder/websocket"
)

var streaming = []string{protocol.FeatureChatStream, protocol.FeatureCancel}

// chatNode connects a fake node owned by owner and waits until the hub routes to its first model.
func (e *env) chatNode(owner int64, name string, o fakenode.Options) {
	e.t.Helper()
	_, tok, err := e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: name, Kind: store.KindNode, Owner: owner})
	if err != nil {
		e.t.Fatal(err)
	}
	o.HubURL, o.Token, o.Name = e.ts.URL, tok, name
	ctx, cancel := context.WithCancel(context.Background())
	e.t.Cleanup(cancel)
	go func() { _ = fakenode.Run(ctx, o) }()
	for i := 0; i < 300; i++ {
		if e.srv.Nodes().Has(o.Models[0].ID) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.t.Fatalf("node %s never connected", name)
}

// sseEvents splits a text/event-stream body into its data payloads.
func sseEvents(t *testing.T, r resp) []string {
	t.Helper()
	if !strings.HasPrefix(r.header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("not an event stream (%d %s): %s", r.status, r.header.Get("Content-Type"), r.body)
	}
	var out []string
	sc := bufio.NewScanner(strings.NewReader(string(r.body)))
	for sc.Scan() {
		if d, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
			out = append(out, d)
		}
	}
	return out
}

// streamText joins the content deltas of a stream and returns the finish reason and the usage chunk.
func streamText(t *testing.T, events []string) (text, finish string, usage map[string]any, done bool) {
	t.Helper()
	for _, ev := range events {
		if ev == "[DONE]" {
			done = true
			continue
		}
		var c struct {
			Object  string `json:"object"`
			Model   string `json:"model"`
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
			Usage map[string]any  `json:"usage"`
			Error json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal([]byte(ev), &c); err != nil {
			t.Fatalf("bad event %q", ev)
		}
		if c.Error != nil {
			finish = "error"
			continue
		}
		if c.Object != "chat.completion.chunk" || c.Model != "llm" {
			t.Fatalf("chunk shape %s", ev)
		}
		for _, ch := range c.Choices {
			text += ch.Delta.Content
			if ch.FinishReason != nil {
				finish = *ch.FinishReason
			}
		}
		if c.Usage != nil {
			usage = c.Usage
		}
	}
	return
}

const chatHi = `{"model":"llm","messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hello there"}]}`

func TestChatCompletionsOnNode(t *testing.T) {
	e := newEnv(t, nil)
	e.node("mac", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("llm")}, Features: streaming})
	key := e.key("app", "client", nil, 0)

	// The model list shows the chat model.
	l := e.do("GET", "/openai/v1/models/llm", key, nil).json(t)
	if l["task"] != "chat" || l["object"] != "model" {
		t.Fatalf("model %v", l)
	}

	// Non-streaming: an OpenAI chat.completion with usage and the path headers.
	r := e.do("POST", "/openai/v1/chat/completions", key, []byte(chatHi))
	var c struct {
		Object  string `json:"object"`
		Model   string `json:"model"`
		ID      string `json:"id"`
		Choices []struct {
			Message struct{ Role, Content string } `json:"message"`
		} `json:"choices"`
		Usage    map[string]int `json:"usage"`
		ServedBy *string        `json:"servedBy"`
	}
	_ = json.Unmarshal(r.body, &c)
	if r.status != 200 || c.Object != "chat.completion" || c.Model != "llm" || c.ID == "" || len(c.Choices) != 1 ||
		c.Choices[0].Message.Content != "echo: hello there" || c.ServedBy != nil {
		t.Fatalf("completion: %d %s", r.status, r.body)
	}
	// prompt = "be brief" + "hello there" = 4 words, completion = 3 words
	if c.Usage["prompt_tokens"] != 4 || c.Usage["completion_tokens"] != 3 || c.Usage["total_tokens"] != 7 {
		t.Fatalf("usage %v", c.Usage)
	}
	if cl, d := pathOf(t, r); cl != "local" || d != protocol.PathHubLAN {
		t.Fatalf("path headers %s %s", cl, d)
	}

	// Streaming from a node that streams: chunks relayed, then the usage chunk and [DONE].
	r = e.do("POST", "/openai/v1/chat/completions", key, []byte(`{"model":"llm","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"one two three"}]}`))
	ev := sseEvents(t, r)
	text, finish, usage, done := streamText(t, ev)
	if r.status != 200 || text != "echo: one two three" || finish != "stop" || !done || usage["total_tokens"] != float64(7) {
		t.Fatalf("stream %d: %q %q %v %v\n%s", r.status, text, finish, usage, done, r.body)
	}
	if len(ev) < 6 { // 4 words + finish + usage + [DONE]
		t.Fatalf("chunks were not relayed one by one: %d events", len(ev))
	}
	if cl, _ := pathOf(t, r); cl != "local" {
		t.Fatalf("stream path header %q", cl)
	}
	// Without include_usage there is no usage chunk.
	r = e.do("POST", "/openai/v1/chat/completions", key, []byte(`{"model":"llm","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if _, _, usage, done := streamText(t, sseEvents(t, r)); usage != nil || !done {
		t.Fatalf("usage without include_usage: %s", r.body)
	}

	// Image input: data URLs reach the node; remote URLs are never fetched.
	img := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(jpegBytes(t))
	body, _ := json.Marshal(map[string]any{"model": "llm", "messages": []any{map[string]any{"role": "user", "content": []any{
		map[string]any{"type": "text", "text": "what is this"},
		map[string]any{"type": "image_url", "image_url": map[string]string{"url": img}}}}}})
	r = e.do("POST", "/openai/v1/chat/completions", key, body)
	if r.status != 200 || !strings.Contains(string(r.body), "[image image/jpeg]") || !strings.Contains(string(r.body), `"prompt_tokens":13`) {
		t.Fatalf("image chat: %d %s", r.status, r.body)
	}
	cases := []struct{ name, body, want string }{
		{"remote image", `{"model":"llm","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.com/a.jpg"}}]}]}`, "not fetched"},
		{"not an image", `{"model":"llm","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,aGVsbG8="}}]}]}`, "does not contain"},
		{"an inline image under another name does not count", `{"model":"llm","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.com/a.jpg"},"Image_URL":{"url":"` + img + `"}}]}]}`, "not fetched"},
		{"nor does its URL", `{"model":"llm","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.com/a.jpg","URL":"` + img + `"}}]}]}`, "not fetched"},
		{"nor does another content", `{"model":"llm","messages":[{"role":"user","content":[{"type":"image_url","image_url":"https://example.com/a.jpg"}],"Content":"hi"}]}`, "not fetched"},
		{"role under another name", `{"model":"llm","messages":[{"Role":"user","content":"hi"}]}`, "role: required"},
		{"audio part", `{"model":"llm","messages":[{"role":"user","content":[{"type":"input_audio"}]}]}`, "not supported"},
		{"no messages", `{"model":"llm"}`, "messages: required"},
		{"empty messages", `{"model":"llm","messages":[]}`, "must not be empty"},
		{"bad stream", `{"model":"llm","stream":"yes","messages":[{"role":"user","content":"x"}]}`, "stream:"},
	}
	for _, tc := range cases {
		if r := e.do("POST", "/openai/v1/chat/completions", key, []byte(tc.body)); r.status != 400 || !strings.Contains(string(r.body), tc.want) {
			t.Errorf("%s: %d %s", tc.name, r.status, r.body)
		}
	}
	// An embedding model is not a chat model, and a chat model is not an embedding model.
	e.node("tv", fakenode.Options{})
	if r := e.do("POST", "/openai/v1/chat/completions", key, []byte(`{"model":"stub-embed","messages":[{"role":"user","content":"x"}]}`)); r.status != 400 ||
		!strings.Contains(string(r.body), "not a chat model") {
		t.Fatalf("embedding model as chat: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/openai/v1/embeddings", key, []byte(`{"model":"llm","input":"x"}`)); r.status != 400 {
		t.Fatalf("chat model as embeddings: %d %s", r.status, r.body)
	}
}

// A node without the chat-stream feature (an older node) still serves stream: true; the hub sends its one-piece
// answer as chunks.
func TestChatStreamFromNonStreamingNode(t *testing.T) {
	e := newEnv(t, nil)
	e.node("old", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("llm")}})
	key := e.key("app", "client", nil, 0)
	r := e.do("POST", "/openai/v1/chat/completions", key, []byte(`{"model":"llm","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"a b"}]}`))
	text, finish, usage, done := streamText(t, sseEvents(t, r))
	if r.status != 200 || text != "echo: a b" || finish != "stop" || !done || usage["prompt_tokens"] != float64(2) {
		t.Fatalf("synthesized stream: %q %q %v %v\n%s", text, finish, usage, done, r.body)
	}
}

func TestChatUsageCountsAgainstTokenLimits(t *testing.T) {
	e := newEnv(t, nil)
	e.node("mac", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("llm")}, Features: streaming})
	_, key := e.adminKeyFor(store.HomeOwner, `{"name":"app","tpmLimit":10}`)
	for i, stream := range []bool{false, true} {
		body := chatHi
		if stream {
			body = strings.Replace(chatHi, `"model":"llm"`, `"model":"llm","stream":true`, 1)
		}
		if r := e.do("POST", "/openai/v1/chat/completions", key, []byte(body)); r.status != 200 {
			t.Fatalf("run %d: %d %s", i, r.status, r.body)
		}
	}
	if n := e.srv.Auth().TokensLastMinute("app"); n != 14 {
		t.Fatalf("tokens counted %d, want 14", n)
	}
	r := e.do("POST", "/openai/v1/chat/completions", key, []byte(chatHi))
	if r.status != 429 || errCode(t, r) != "token_rate_limited" || !strings.Contains(string(r.body), `"type":"rate_limit_error"`) {
		t.Fatalf("tpm: %d %s", r.status, r.body)
	}
}

// A stream that the node ends with its own error counts what was delivered, like one that is cut; an error before the
// first text counts nothing.
func TestChatStreamEndedByNodeErrorCountsTokens(t *testing.T) {
	e := newEnv(t, nil)
	e.node("mac", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("late"), fakenode.ChatModel("early")}, Features: streaming,
		Handle: func(c *websocket.Conn, run protocol.Run) (protocol.Result, bool) {
			for i := 0; run.Model == "late" && i < 100; i++ {
				b, _ := json.Marshal(protocol.Chunk{Type: protocol.TypeChunk, ID: run.ID, Data: json.RawMessage(`{"choices":[{"index":0,"delta":{"content":"word"}}]}`)})
				_ = c.Write(context.Background(), websocket.MessageText, b)
			}
			return protocol.Result{Status: 500, Body: json.RawMessage(`{"error":{"code":"internal","message":"out of memory"}}`)}, true
		}})
	_, key := e.adminKeyFor(store.HomeOwner, `{"name":"app","tpmLimit":200}`)
	run := func(model string) resp {
		return e.do("POST", "/openai/v1/chat/completions", key, []byte(`{"model":"`+model+`","stream":true,"messages":[{"role":"user","content":"`+strings.Repeat("word ", 200)+`"}]}`))
	}
	if r := run("early"); r.status != 500 || e.srv.Auth().TokensLastMinute("app") != 0 {
		t.Fatalf("error before the first text: %d, %d tokens: %s", r.status, e.srv.Auth().TokensLastMinute("app"), r.body)
	}
	if r := run("late"); r.status != 200 || !strings.Contains(string(r.body), "out of memory") {
		t.Fatalf("%d %s", r.status, r.body)
	}
	if n := e.srv.Auth().TokensLastMinute("app"); n != 351 { // (4 + 1000 characters) / 4 in, 400 / 4 out
		t.Errorf("tokens counted %d, want 351", n)
	}
	if r := run("late"); r.status != 429 {
		t.Errorf("over the limit: %d", r.status)
	}
	if m := string(e.do("GET", "/metrics", adminKey, nil).body); !strings.Contains(m, `aigateway_tokens_total{node="mac",kind="output"} 100`) {
		t.Errorf("token metric:\n%s", m)
	}
}

func TestChatRefusals(t *testing.T) {
	e := newEnv(t, nil)
	bob := e.owner("bob")
	e.chatNode(store.HomeOwner, "mac", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("llm")}, Features: streaming})
	e.chatNode(bob, "bobs-pc", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("bob-llm")}, Features: streaming})

	// Scope: a key limited to other models sees the chat model as missing.
	scoped := e.key("scoped", "client", []string{"other-*"}, 0)
	if r := e.do("POST", "/openai/v1/chat/completions", scoped, []byte(chatHi)); r.status != 404 || errCode(t, r) != "model_not_found" {
		t.Fatalf("scope: %d %s", r.status, r.body)
	}
	if r := e.do("GET", "/openai/v1/models", scoped, nil); strings.Contains(string(r.body), `"llm"`) {
		t.Fatalf("scoped model list: %s", r.body)
	}
	// Reach: the marketplace is off, so another owner's node is invisible to the home owner's keys.
	home := e.key("home", "client", nil, 0)
	if r := e.do("POST", "/openai/v1/chat/completions", home, []byte(strings.Replace(chatHi, `"llm"`, `"bob-llm"`, 1))); r.status != 404 {
		t.Fatalf("reach: %d %s", r.status, r.body)
	}
	// ... while bob's own key uses it.
	bobKey := e.reachKey("bob-app", store.KindClient, bob, "")
	if r := e.do("POST", "/openai/v1/chat/completions", bobKey, []byte(strings.Replace(chatHi, `"llm"`, `"bob-llm"`, 1))); r.status != 200 {
		t.Fatalf("own node: %d %s", r.status, r.body)
	}
	// Local only: refused through Cloudflare, with the path-missing header; served from the LAN.
	local := e.localKey("lan-app", true)
	r := e.do("POST", "/openai/v1/chat/completions", local, []byte(chatHi), viaCloudflare...)
	if r.status != 409 || errCode(t, r) != "not_local" || r.header.Get(HeaderPathMissing) != "client-lan" {
		t.Fatalf("local via cloudflare: %d %v %s", r.status, r.header, r.body)
	}
	streamHi := strings.Replace(chatHi, `"model":"llm"`, `"model":"llm","stream":true`, 1)
	if r := e.do("POST", "/openai/v1/chat/completions", local, []byte(streamHi), viaCloudflare...); r.status != 409 {
		t.Fatalf("local stream via cloudflare: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/openai/v1/chat/completions", local, []byte(streamHi)); r.status != 200 || r.header.Get(HeaderPath) != "local" {
		t.Fatalf("local from the LAN: %d %v", r.status, r.header)
	}
	// Unknown model, no providers configured.
	if r := e.do("POST", "/openai/v1/chat/completions", home, []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"x"}]}`)); r.status != 404 ||
		!strings.Contains(string(r.body), "not configured") {
		t.Fatalf("unknown model: %d %s", r.status, r.body)
	}
}

// A node lost mid-stream: the client gets the chunks so far and an error event (no [DONE]); the run is not retried
// on another node (that would repeat the answer).
func TestChatNodeDisconnectMidStream(t *testing.T) {
	e := newEnv(t, nil)
	e.node("flaky", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("llm")}, Features: streaming, ChatDropAfter: 2})
	key := e.key("app", "client", nil, 0)
	r := e.do("POST", "/openai/v1/chat/completions", key, []byte(`{"model":"llm","stream":true,"messages":[{"role":"user","content":"one two three four"}]}`))
	ev := sseEvents(t, r)
	text, finish, _, done := streamText(t, ev)
	if r.status != 200 || text != "echo: one" || finish != "error" || done {
		t.Fatalf("mid-stream drop: %q %q %v\n%s", text, finish, done, r.body)
	}
	if !strings.Contains(ev[len(ev)-1], "peer_unavailable") {
		t.Fatalf("last event %s", ev[len(ev)-1])
	}
	// Lost before the first chunk, the run is retried on another node as usual.
	e2 := newEnv(t, nil)
	e2.node("a-gone", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("llm")}, Features: streaming,
		Handle: func(c *websocket.Conn, _ protocol.Run) (protocol.Result, bool) {
			_ = c.CloseNow()
			return protocol.Result{}, false
		}})
	e2.node("b-good", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("llm")}, Features: streaming})
	for i := 0; i < 300 && len(e2.srv.Nodes().Candidates("llm")) < 2; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	key2 := e2.key("app", "client", nil, 0)
	r = e2.do("POST", "/openai/v1/chat/completions", key2, []byte(`{"model":"llm","stream":true,"messages":[{"role":"user","content":"x"}]}`))
	if text, _, _, done := streamText(t, sseEvents(t, r)); text != "echo: x" || !done {
		t.Fatalf("retry before the first chunk: %s", r.body)
	}
}

// A client that goes away mid-stream makes the hub tell the node to stop (cancel frame).
func TestChatClientGoneCancelsNode(t *testing.T) {
	e := newEnv(t, nil)
	var canceled atomic.Int32
	e.node("mac", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("llm")}, Features: streaming, ChatChunkDelay: 50 * time.Millisecond,
		OnFrame: func(typ string, _ []byte) {
			if typ == protocol.TypeCancel {
				canceled.Add(1)
			}
		}})
	key := e.key("app", "client", nil, 0)
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", e.ts.URL+"/openai/v1/chat/completions",
		strings.NewReader(`{"model":"llm","stream":true,"messages":[{"role":"user","content":"`+strings.Repeat("word ", 100)+`"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(res.Body)
	if line, _ := br.ReadString('\n'); !strings.HasPrefix(line, "data: ") {
		t.Fatalf("first line %q", line)
	}
	cancel()
	res.Body.Close()
	for i := 0; i < 200 && canceled.Load() == 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if canceled.Load() == 0 {
		t.Fatal("the node was not told to cancel")
	}
}
