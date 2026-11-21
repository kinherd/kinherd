// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

type namedEvent struct {
	name string
	data map[string]any
}

// namedSSE splits an event stream with "event:" lines into named events (Messages API and Responses streams).
func namedSSE(t *testing.T, r resp) []namedEvent {
	t.Helper()
	if !strings.HasPrefix(r.header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("not an event stream (%d %s): %s", r.status, r.header.Get("Content-Type"), r.body)
	}
	var out []namedEvent
	name := ""
	sc := bufio.NewScanner(strings.NewReader(string(r.body)))
	for sc.Scan() {
		line := sc.Text()
		if n, ok := strings.CutPrefix(line, "event: "); ok {
			name = n
		} else if d, ok := strings.CutPrefix(line, "data: "); ok {
			var m map[string]any
			if err := json.Unmarshal([]byte(d), &m); err != nil {
				t.Fatalf("event %s data not JSON: %s", name, d)
			}
			out = append(out, namedEvent{name, m})
			name = ""
		}
	}
	return out
}

func eventNames(evs []namedEvent) string {
	var n []string
	for _, e := range evs {
		n = append(n, e.name)
	}
	return strings.Join(n, ",")
}

// anthropicText joins a stream's text deltas and returns the final stop reason and output tokens.
func anthropicText(evs []namedEvent) (text, stop string, out float64) {
	for _, e := range evs {
		switch e.name {
		case "content_block_delta":
			if d := e.data["delta"].(map[string]any); d["type"] == "text_delta" {
				text += d["text"].(string)
			}
		case "message_delta":
			stop, _ = e.data["delta"].(map[string]any)["stop_reason"].(string)
			out, _ = e.data["usage"].(map[string]any)["output_tokens"].(float64)
		}
	}
	return
}

const msgHi = `{"model":"llm","max_tokens":64,"system":"be brief","messages":[{"role":"user","content":"hello there"}]}`

func TestAnthropicMessagesOnNode(t *testing.T) {
	e := newEnv(t, nil)
	var last atomic.Value
	e.node("mac", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("llm")}, Features: streaming,
		Seen: func(r protocol.Run) {
			b, _ := base64.StdEncoding.DecodeString(r.BodyB64)
			last.Store(string(b))
		}})
	key := e.key("app", "client", nil, 0)

	// x-api-key (ANTHROPIC_API_KEY) and anthropic-version, as the Messages API SDKs send them
	r := e.do("POST", "/anthropic/v1/messages?beta=true", "", []byte(msgHi), "X-Api-Key", key, "Anthropic-Version", "2023-06-01", "Content-Type", "application/json")
	var m struct {
		ID, Type, Role, Model string
		StopReason            string `json:"stop_reason"`
		Content               []struct{ Type, Text string }
		Usage                 map[string]int `json:"usage"`
	}
	if err := json.Unmarshal(r.body, &m); err != nil || r.status != 200 || m.Type != "message" || m.Role != "assistant" || m.Model != "llm" ||
		!strings.HasPrefix(m.ID, "msg_") || m.StopReason != "end_turn" || len(m.Content) != 1 || m.Content[0].Text != "echo: hello there" {
		t.Fatalf("message: %d %s", r.status, r.body)
	}
	if m.Usage["input_tokens"] != 4 || m.Usage["output_tokens"] != 3 {
		t.Fatalf("usage %v", m.Usage)
	}
	if cl, d := pathOf(t, r); cl != "local" || d != protocol.PathHubLAN {
		t.Fatalf("path headers %s %s", cl, d)
	}
	var sent map[string]json.RawMessage
	_ = json.Unmarshal([]byte(last.Load().(string)), &sent)
	if string(sent["max_tokens"]) != "64" || !strings.Contains(string(sent["messages"]), `"role":"system"`) || sent["stream"] != nil {
		t.Fatalf("node body: %s", last.Load())
	}
	// max_tokens is clamped to openai.maxTokens like chat completions
	if r := e.do("POST", "/anthropic/v1/messages", key, []byte(strings.Replace(msgHi, `"max_tokens":64`, `"max_tokens":999999`, 1))); r.status != 200 {
		t.Fatalf("big max_tokens: %d %s", r.status, r.body)
	}
	_ = json.Unmarshal([]byte(last.Load().(string)), &sent)
	if string(sent["max_tokens"]) != "4096" {
		t.Fatalf("max_tokens not clamped: %s", sent["max_tokens"])
	}

	// Authorization: Bearer (ANTHROPIC_AUTH_TOKEN) works too; streaming gives the Messages API event sequence
	r = e.do("POST", "/anthropic/v1/messages", key, []byte(strings.Replace(msgHi, `"model":"llm"`, `"model":"llm","stream":true`, 1)))
	evs := namedSSE(t, r)
	names := eventNames(evs)
	if r.status != 200 || !strings.HasPrefix(names, "message_start,ping,content_block_start,content_block_delta") ||
		!strings.HasSuffix(names, "content_block_stop,message_delta,message_stop") {
		t.Fatalf("stream events %s\n%s", names, r.body)
	}
	if text, stop, out := anthropicText(evs); text != "echo: hello there" || stop != "end_turn" || out != 3 {
		t.Fatalf("stream %q %q %v", text, stop, out)
	}
	if cl, _ := pathOf(t, r); cl != "local" {
		t.Fatalf("stream path header %q", cl)
	}

	// images as base64 blocks reach the node as data URLs
	img := base64.StdEncoding.EncodeToString(jpegBytes(t))
	body := `{"model":"llm","max_tokens":10,"messages":[{"role":"user","content":[{"type":"text","text":"what"},{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"` + img + `"}}]}]}`
	if r := e.do("POST", "/anthropic/v1/messages", key, []byte(body)); r.status != 200 || !strings.Contains(string(r.body), "[image image/jpeg]") {
		t.Fatalf("image: %d %s", r.status, r.body)
	}

	// count_tokens: an estimate, nothing runs on the node
	runs := last.Load()
	r = e.do("POST", "/anthropic/v1/messages/count_tokens", key, []byte(`{"model":"llm","messages":[{"role":"user","content":"hello there friend"}]}`))
	if r.status != 200 || r.json(t)["input_tokens"].(float64) < 1 || last.Load() != runs {
		t.Fatalf("count_tokens: %d %s", r.status, r.body)
	}

	// models: node chat models only, in the Messages API list shape
	e.node("tv", fakenode.Options{})
	l := e.do("GET", "/anthropic/v1/models", key, nil).json(t)
	data := l["data"].([]any)
	if len(data) != 1 || data[0].(map[string]any)["id"] != "llm" || data[0].(map[string]any)["type"] != "model" || l["has_more"] != false {
		t.Fatalf("models %v", l)
	}
	if r := e.do("GET", "/anthropic/v1/models/llm", key, nil); r.status != 200 || r.json(t)["display_name"] != "llm" {
		t.Fatalf("model: %d %s", r.status, r.body)
	}
	if r := e.do("GET", "/anthropic/v1/models/stub-embed", key, nil); r.status != 404 {
		t.Fatalf("embedding model listed: %d %s", r.status, r.body)
	}

	// errors in the Messages API shape
	for _, tc := range []struct {
		name, method, path, body string
		status                   int
		typ                      string
	}{
		{"no max_tokens", "POST", "/anthropic/v1/messages", `{"model":"llm","messages":[{"role":"user","content":"x"}]}`, 400, "invalid_request_error"},
		{"bad image", "POST", "/anthropic/v1/messages", `{"model":"llm","max_tokens":1,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGVsbG8="}}]}]}`, 400, "invalid_request_error"},
		{"unknown model", "POST", "/anthropic/v1/messages", `{"model":"no-such-chat-model","max_tokens":1,"messages":[{"role":"user","content":"x"}]}`, 404, "not_found_error"},
		{"not a chat model", "POST", "/anthropic/v1/messages", `{"model":"stub-embed","max_tokens":1,"messages":[{"role":"user","content":"x"}]}`, 400, "invalid_request_error"},
		{"get messages", "GET", "/anthropic/v1/messages", ``, 405, "invalid_request_error"},
		{"unknown endpoint", "POST", "/anthropic/v1/complete", `{}`, 404, "not_found_error"},
	} {
		var b []byte
		if tc.body != "" {
			b = []byte(tc.body)
		}
		r := e.do(tc.method, tc.path, key, b)
		var er struct {
			Type  string
			Error struct{ Type, Message string }
		}
		if json.Unmarshal(r.body, &er) != nil || r.status != tc.status || er.Type != "error" || er.Error.Type != tc.typ || er.Error.Message == "" {
			t.Errorf("%s: %d %s", tc.name, r.status, r.body)
		}
	}
}

func TestAnthropicMessagesTools(t *testing.T) {
	for _, features := range [][]string{streaming, nil} { // streamed by the node, and synthesized by the hub
		e := newEnv(t, nil)
		e.node("mac", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("llm")}, Features: features})
		key := e.key("app", "client", nil, 0)
		ask := `{"model":"llm","max_tokens":100,"messages":[{"role":"user","content":"Lisbon"}],"tools":[{"name":"get_weather","description":"weather","input_schema":{"type":"object","properties":{"q":{"type":"string"}}}}],"tool_choice":{"type":"auto"}`
		r := e.do("POST", "/anthropic/v1/messages", key, []byte(ask+`}`))
		var m struct {
			StopReason string `json:"stop_reason"`
			Content    []struct {
				Type, ID, Name string
				Input          map[string]any
			}
		}
		if err := json.Unmarshal(r.body, &m); err != nil || r.status != 200 || m.StopReason != "tool_use" || len(m.Content) != 1 ||
			m.Content[0].Type != "tool_use" || m.Content[0].ID != "call_1" || m.Content[0].Name != "get_weather" || m.Content[0].Input["q"] != "Lisbon" {
			t.Fatalf("tool_use: %d %s", r.status, r.body)
		}
		r = e.do("POST", "/anthropic/v1/messages", key, []byte(ask+`,"stream":true}`))
		evs := namedSSE(t, r)
		var args, stop string
		var started map[string]any
		for _, ev := range evs {
			switch ev.name {
			case "content_block_start":
				started = ev.data["content_block"].(map[string]any)
			case "content_block_delta":
				d := ev.data["delta"].(map[string]any)
				if d["type"] != "input_json_delta" {
					t.Fatalf("delta %v", d)
				}
				args += d["partial_json"].(string)
			case "message_delta":
				stop = ev.data["delta"].(map[string]any)["stop_reason"].(string)
			}
		}
		if started["type"] != "tool_use" || started["name"] != "get_weather" || args != fakenode.ToolArgs("Lisbon") || stop != "tool_use" {
			t.Fatalf("streamed tool_use (%v): %v %q %q\n%s", features, started, args, stop, r.body)
		}
		// the follow-up with tool_use and tool_result blocks
		follow := `{"model":"llm","max_tokens":100,"messages":[{"role":"user","content":"Lisbon"},` +
			`{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"get_weather","input":{"q":"Lisbon"}}]},` +
			`{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":"sunny 21C"}]}],"tools":[{"name":"get_weather","input_schema":{"type":"object"}}]}`
		if r := e.do("POST", "/anthropic/v1/messages", key, []byte(follow)); r.status != 200 || !strings.Contains(string(r.body), "echo: sunny 21C") ||
			!strings.Contains(string(r.body), `"stop_reason":"end_turn"`) {
			t.Fatalf("tool_result: %d %s", r.status, r.body)
		}
	}
}

// The /anthropic route keeps every hub rule of /openai/v1/chat/completions: client keys only, scopes, reach,
// local-only keys, token limits, sealing refused, node lost mid-stream.
func TestAnthropicMessagesHubRules(t *testing.T) {
	e := newEnv(t, nil)
	bob := e.owner("bob")
	e.chatNode(store.HomeOwner, "mac", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("llm")}, Features: streaming})
	e.chatNode(bob, "bobs-pc", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("bob-llm")}, Features: streaming})
	key := e.key("app", "client", nil, 0)

	// no key, a wrong key: 401 authentication_error
	for _, hdr := range [][]string{nil, {"X-Api-Key", "sk-aigw-wrong"}} {
		r := e.do("POST", "/anthropic/v1/messages", "", []byte(msgHi), hdr...)
		if r.status != 401 || !strings.Contains(string(r.body), `"authentication_error"`) {
			t.Fatalf("no key: %d %s", r.status, r.body)
		}
	}
	// node keys are refused as on /openai
	nodeKey := e.key("some-node", "node", nil, 0)
	if r := e.do("POST", "/anthropic/v1/messages", nodeKey, []byte(msgHi)); r.status != 403 || !strings.Contains(string(r.body), `"permission_error"`) {
		t.Fatalf("node key: %d %s", r.status, r.body)
	}
	// scope
	scoped := e.key("scoped", "client", []string{"other-*"}, 0)
	if r := e.do("POST", "/anthropic/v1/messages", scoped, []byte(msgHi)); r.status != 404 || errCode(t, r) != "model_not_found" {
		t.Fatalf("scope: %d %s", r.status, r.body)
	}
	if r := e.do("GET", "/anthropic/v1/models", scoped, nil); strings.Contains(string(r.body), `"llm"`) {
		t.Fatalf("scoped models: %s", r.body)
	}
	if r := e.do("POST", "/anthropic/v1/messages/count_tokens", scoped, []byte(msgHi)); r.status != 404 {
		t.Fatalf("scoped count_tokens: %d %s", r.status, r.body)
	}
	// reach: another owner's node is invisible, bob's own key uses it
	bobMsg := strings.Replace(msgHi, `"llm"`, `"bob-llm"`, 1)
	if r := e.do("POST", "/anthropic/v1/messages", key, []byte(bobMsg)); r.status != 404 {
		t.Fatalf("reach: %d %s", r.status, r.body)
	}
	bobKey := e.reachKey("bob-app", store.KindClient, bob, "")
	if r := e.do("POST", "/anthropic/v1/messages", bobKey, []byte(bobMsg)); r.status != 200 {
		t.Fatalf("own node: %d %s", r.status, r.body)
	}
	// local only: refused through Cloudflare, served from the LAN
	local := e.localKey("lan-app", true)
	r := e.do("POST", "/anthropic/v1/messages", local, []byte(msgHi), viaCloudflare...)
	if r.status != 409 || errCode(t, r) != "not_local" || r.header.Get(HeaderPathMissing) != "client-lan" {
		t.Fatalf("local via cloudflare: %d %v %s", r.status, r.header, r.body)
	}
	if r := e.do("POST", "/anthropic/v1/messages/count_tokens", local, []byte(msgHi), viaCloudflare...); r.status != 409 || errCode(t, r) != "not_local" {
		t.Fatalf("local count_tokens via cloudflare: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/anthropic/v1/messages/count_tokens", local, []byte(msgHi)); r.status != 200 {
		t.Fatalf("local count_tokens from the LAN: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/anthropic/v1/messages", local, []byte(msgHi)); r.status != 200 || r.header.Get(HeaderPath) != "local" {
		t.Fatalf("local from the LAN: %d %s", r.status, r.body)
	}
	// sealed bodies: the hub cannot translate what it cannot read
	if r := e.do("POST", "/anthropic/v1/messages", key, []byte(msgHi), "Content-Type", "application/aigw-sealed"); r.status != 415 ||
		!strings.Contains(string(r.body), `"type":"error"`) {
		t.Fatalf("sealed: %d %s", r.status, r.body)
	}
	// the audit log records the route
	e.st.Flush()
	if es, _, _ := e.st.AuditPage(100, 0, "lan-app", ""); !containsEndpoint(es, "/anthropic/v1/messages") {
		t.Fatalf("audit: %v", es)
	}

	// token limits count the node's usage and refuse with the Messages API rate_limit_error
	_, tpm := e.adminKeyFor(store.HomeOwner, `{"name":"tpm-app","tpmLimit":10}`)
	for i := 0; i < 2; i++ {
		if r := e.do("POST", "/anthropic/v1/messages", tpm, []byte(msgHi)); r.status != 200 {
			t.Fatalf("run %d: %d %s", i, r.status, r.body)
		}
	}
	if n := e.srv.Auth().TokensLastMinute("tpm-app"); n != 14 {
		t.Fatalf("tokens counted %d, want 14", n)
	}
	if r := e.do("POST", "/anthropic/v1/messages", tpm, []byte(msgHi)); r.status != 429 || errCode(t, r) != "token_rate_limited" ||
		!strings.Contains(string(r.body), `"rate_limit_error"`) {
		t.Fatalf("tpm: %d %s", r.status, r.body)
	}
}

func containsEndpoint(es []store.Entry, ep string) bool {
	for _, x := range es {
		if x.Endpoint == ep {
			return true
		}
	}
	return false
}

func TestAnthropicMessagesNodeLostMidStream(t *testing.T) {
	e := newEnv(t, nil)
	e.node("flaky", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("llm")}, Features: streaming, ChatDropAfter: 2})
	key := e.key("app", "client", nil, 0)
	r := e.do("POST", "/anthropic/v1/messages", key, []byte(`{"model":"llm","max_tokens":10,"stream":true,"messages":[{"role":"user","content":"one two three four"}]}`))
	evs := namedSSE(t, r)
	lastEv := evs[len(evs)-1]
	if text, _, _ := anthropicText(evs); text != "echo: one" || lastEv.name != "error" ||
		lastEv.data["error"].(map[string]any)["code"] != "peer_unavailable" || strings.Contains(eventNames(evs), "message_stop") {
		t.Fatalf("mid-stream drop: %s\n%s", eventNames(evs), r.body)
	}
}
