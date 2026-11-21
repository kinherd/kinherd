// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

const respHi = `{"model":"llm","instructions":"be brief","input":"hello there","store":true}`

func TestResponsesOnNode(t *testing.T) {
	e := newEnv(t, nil)
	e.node("mac", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("llm")}, Features: streaming})
	key := e.key("app", "client", nil, 0)

	r := e.do("POST", "/openai/v1/responses", key, []byte(respHi))
	var resp struct {
		ID, Object, Status, Model string
		Store                     bool
		Instructions              string
		Output                    []struct {
			Type, Role string
			Content    []struct{ Type, Text string }
		}
		Usage map[string]any
	}
	if err := json.Unmarshal(r.body, &resp); err != nil || r.status != 200 || resp.Object != "response" || resp.Status != "completed" || resp.Store ||
		!strings.HasPrefix(resp.ID, "resp_") || resp.Instructions != "be brief" || len(resp.Output) != 1 || resp.Output[0].Content[0].Text != "echo: hello there" {
		t.Fatalf("response: %d %s", r.status, r.body)
	}
	if resp.Usage["input_tokens"] != float64(4) || resp.Usage["output_tokens"] != float64(3) || resp.Usage["total_tokens"] != float64(7) {
		t.Fatalf("usage %v", resp.Usage)
	}
	if cl, _ := pathOf(t, r); cl != "local" {
		t.Fatalf("path %s", cl)
	}

	// streaming
	r = e.do("POST", "/openai/v1/responses", key, []byte(strings.Replace(respHi, `"model":"llm"`, `"model":"llm","stream":true`, 1)))
	evs := namedSSE(t, r)
	names := eventNames(evs)
	if r.status != 200 || !strings.HasPrefix(names, "response.created,response.in_progress,response.output_item.added,response.content_part.added,response.output_text.delta") ||
		!strings.HasSuffix(names, "response.output_text.done,response.content_part.done,response.output_item.done,response.completed") {
		t.Fatalf("stream %s", names)
	}
	var text string
	for _, ev := range evs {
		if ev.name == "response.output_text.delta" {
			text += ev.data["delta"].(string)
		}
	}
	done := evs[len(evs)-1].data["response"].(map[string]any)
	if text != "echo: hello there" || done["usage"].(map[string]any)["total_tokens"] != float64(7) {
		t.Fatalf("stream text %q %v", text, done)
	}

	// stateless: no stored responses
	for _, tc := range []struct {
		method, path, body string
		status             int
		want               string
	}{
		{"POST", "/openai/v1/responses", `{"model":"llm","input":"x","previous_response_id":"resp_abc"}`, 400, "previous_response_id"},
		{"GET", "/openai/v1/responses/resp_abc", ``, 404, "not stored"},
		{"GET", "/openai/v1/responses", ``, 405, "POST"},
		{"POST", "/openai/v1/responses", `{"model":"llm","input":"x","tools":[{"type":"web_search"}]}`, 400, "function"},
		{"POST", "/openai/v1/responses", `{"model":"gpt-5","input":"x"}`, 404, "no node offers"},
		{"POST", "/openai/v1/responses", `{"model":"llm","input":[{"role":"user","content":[{"type":"input_image","image_url":"https://example.com/a.jpg"}]}]}`, 400, "not fetched"},
	} {
		var b []byte
		if tc.body != "" {
			b = []byte(tc.body)
		}
		r := e.do(tc.method, tc.path, key, b)
		if r.status != tc.status || !strings.Contains(string(r.body), tc.want) || !strings.Contains(string(r.body), `"type":"`) {
			t.Errorf("%s %s: %d %s", tc.method, tc.path, r.status, r.body)
		}
	}
}

func TestResponsesTools(t *testing.T) {
	for _, features := range [][]string{streaming, nil} {
		e := newEnv(t, nil)
		e.node("mac", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("llm")}, Features: features})
		key := e.key("app", "client", nil, 0)
		ask := `{"model":"llm","input":"Lisbon","tools":[{"type":"function","name":"get_weather","parameters":{"type":"object"}}]`
		r := e.do("POST", "/openai/v1/responses", key, []byte(ask+`}`))
		var resp struct {
			Output []struct{ Type, CallID, Name, Arguments string } `json:"output"`
		}
		_ = json.Unmarshal(r.body, &resp)
		if r.status != 200 || len(resp.Output) != 1 || resp.Output[0].Type != "function_call" || resp.Output[0].Name != "get_weather" ||
			resp.Output[0].Arguments != fakenode.ToolArgs("Lisbon") {
			t.Fatalf("function_call: %d %s", r.status, r.body)
		}
		r = e.do("POST", "/openai/v1/responses", key, []byte(ask+`,"stream":true}`))
		var args string
		var added map[string]any
		for _, ev := range namedSSE(t, r) {
			switch ev.name {
			case "response.output_item.added":
				added = ev.data["item"].(map[string]any)
			case "response.function_call_arguments.delta":
				args += ev.data["delta"].(string)
			}
		}
		if added["type"] != "function_call" || added["call_id"] != "call_1" || args != fakenode.ToolArgs("Lisbon") {
			t.Fatalf("streamed call (%v): %v %q\n%s", features, added, args, r.body)
		}
		follow := `{"model":"llm","input":[{"role":"user","content":"Lisbon"},{"type":"function_call","call_id":"call_1","name":"get_weather","arguments":"{}"},` +
			`{"type":"function_call_output","call_id":"call_1","output":"sunny 21C"}],"tools":[{"type":"function","name":"get_weather"}]}`
		if r := e.do("POST", "/openai/v1/responses", key, []byte(follow)); r.status != 200 || !strings.Contains(string(r.body), "echo: sunny 21C") {
			t.Fatalf("function_call_output: %d %s", r.status, r.body)
		}
	}
}

func TestResponsesHubRules(t *testing.T) {
	e := newEnv(t, nil)
	e.chatNode(store.HomeOwner, "mac", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("llm")}, Features: streaming})
	key := e.key("app", "client", nil, 0)
	if r := e.do("POST", "/openai/v1/responses", "", []byte(respHi)); r.status != 401 {
		t.Fatalf("no key: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/openai/v1/responses", e.key("n", "node", nil, 0), []byte(respHi)); r.status != 403 {
		t.Fatalf("node key: %d %s", r.status, r.body)
	}
	scoped := e.key("scoped", "client", []string{"other-*"}, 0)
	if r := e.do("POST", "/openai/v1/responses", scoped, []byte(respHi)); r.status != 404 || errCode(t, r) != "model_not_found" {
		t.Fatalf("scope: %d %s", r.status, r.body)
	}
	local := e.localKey("lan-app", true)
	if r := e.do("POST", "/openai/v1/responses", local, []byte(respHi), viaCloudflare...); r.status != 409 || errCode(t, r) != "not_local" {
		t.Fatalf("local via cloudflare: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/openai/v1/responses", local, []byte(respHi)); r.status != 200 {
		t.Fatalf("local from the LAN: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/openai/v1/responses", key, []byte(respHi), "Content-Type", "application/aigw-sealed"); r.status != 415 {
		t.Fatalf("sealed: %d %s", r.status, r.body)
	}
	_, tpm := e.adminKeyFor(store.HomeOwner, `{"name":"tpm-app","tpmLimit":10}`)
	for i := 0; i < 2; i++ {
		if r := e.do("POST", "/openai/v1/responses", tpm, []byte(respHi)); r.status != 200 {
			t.Fatalf("run %d: %d %s", i, r.status, r.body)
		}
	}
	if r := e.do("POST", "/openai/v1/responses", tpm, []byte(respHi)); r.status != 429 || errCode(t, r) != "token_rate_limited" {
		t.Fatalf("tpm: %d %s", r.status, r.body)
	}
	// a node lost mid-stream ends with response.failed
	e2 := newEnv(t, nil)
	e2.node("flaky", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("llm")}, Features: streaming, ChatDropAfter: 2})
	r := e2.do("POST", "/openai/v1/responses", e2.key("app", "client", nil, 0), []byte(`{"model":"llm","stream":true,"input":"one two three four"}`))
	evs := namedSSE(t, r)
	last := evs[len(evs)-1]
	if last.name != "response.failed" || last.data["response"].(map[string]any)["error"].(map[string]any)["code"] != "peer_unavailable" {
		t.Fatalf("mid-stream drop: %s", eventNames(evs))
	}
}
