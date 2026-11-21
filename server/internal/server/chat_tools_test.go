// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/jsonobj"
	"kinherd.dev/hub/server/internal/protocol"
)

const toolWeather = `{"type":"function","function":{"name":"get_weather","description":"weather in a city","parameters":{"type":"object","properties":{"q":{"type":"string"}}}}}`

const toolAsk = `{"model":"llm","messages":[{"role":"user","content":"Lisbon"}],"tools":[` + toolWeather + `],"tool_choice":"auto","parallel_tool_calls":false`

// toolStream joins a stream's delta.tool_calls by index and returns the calls' names, ids and arguments, the
// finish reason and whether every tool call delta carried an index.
func toolStream(t *testing.T, events []string) (names, ids, args map[int]string, finish string, indexed, done bool) {
	t.Helper()
	names, ids, args, indexed = map[int]string{}, map[int]string{}, map[int]string{}, true
	for _, ev := range events {
		if ev == "[DONE]" {
			done = true
			continue
		}
		var c struct {
			Choices []struct {
				Delta struct {
					ToolCalls []struct {
						Index    *int   `json:"index"`
						ID       string `json:"id"`
						Function struct{ Name, Arguments string }
					} `json:"tool_calls"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(ev), &c); err != nil {
			t.Fatalf("bad event %q", ev)
		}
		for _, ch := range c.Choices {
			for _, tc := range ch.Delta.ToolCalls {
				if tc.Index == nil {
					indexed = false
					continue
				}
				names[*tc.Index] += tc.Function.Name
				ids[*tc.Index] += tc.ID
				args[*tc.Index] += tc.Function.Arguments
			}
			if ch.FinishReason != nil {
				finish = *ch.FinishReason
			}
		}
	}
	return
}

// Tool calling through the hub on a node chat model: tools, tool_choice and parallel_tool_calls reach the node,
// tool_calls and finish_reason "tool_calls" come back in one piece and streamed (also synthesized from an older
// node's one-piece answer), and the follow-up with assistant tool_calls and a role "tool" message goes through.
func TestChatToolCalls(t *testing.T) {
	e := newEnv(t, nil)
	var last atomic.Value
	e.node("mac", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("llm")}, Features: streaming,
		Seen: func(r protocol.Run) {
			b, _ := base64.StdEncoding.DecodeString(r.BodyB64)
			last.Store(string(b))
		}})
	key := e.key("app", "client", nil, 0)

	r := e.do("POST", "/openai/v1/chat/completions", key, []byte(toolAsk+`}`))
	var c struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content   *string `json:"content"`
				ToolCalls []struct {
					ID, Type string
					Function struct{ Name, Arguments string }
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage map[string]int `json:"usage"`
	}
	if err := json.Unmarshal(r.body, &c); err != nil || r.status != 200 || len(c.Choices) != 1 || c.Choices[0].FinishReason != "tool_calls" ||
		c.Choices[0].Message.Content != nil || len(c.Choices[0].Message.ToolCalls) != 1 {
		t.Fatalf("tool call: %d %s", r.status, r.body)
	}
	if tc := c.Choices[0].Message.ToolCalls[0]; tc.ID != "call_1" || tc.Type != "function" || tc.Function.Name != "get_weather" ||
		tc.Function.Arguments != fakenode.ToolArgs("Lisbon") || c.Usage["completion_tokens"] != 5 {
		t.Fatalf("tool call fields: %+v %v", tc, c.Usage)
	}
	var sent map[string]json.RawMessage
	_ = json.Unmarshal([]byte(last.Load().(string)), &sent)
	if string(sent["tool_choice"]) != `"auto"` || string(sent["parallel_tool_calls"]) != "false" || !strings.Contains(string(sent["tools"]), `"get_weather"`) {
		t.Fatalf("tool fields not forwarded: %s", last.Load())
	}

	// streamed: delta.tool_calls relayed with their index, the arguments in parts
	r = e.do("POST", "/openai/v1/chat/completions", key, []byte(toolAsk+`,"stream":true}`))
	names, ids, args, finish, indexed, done := toolStream(t, sseEvents(t, r))
	if names[0] != "get_weather" || ids[0] != "call_1" || args[0] != fakenode.ToolArgs("Lisbon") || finish != "tool_calls" || !indexed || !done {
		t.Fatalf("streamed tool call: %v %v %v %q %v %v\n%s", names, ids, args, finish, indexed, done, r.body)
	}

	// the follow-up: the assistant's tool_calls (content null) and the tool result
	follow := `{"model":"llm","tools":[` + toolWeather + `],"messages":[{"role":"user","content":"Lisbon"},` +
		`{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"q\":\"Lisbon\"}"}}]},` +
		`{"role":"tool","tool_call_id":"call_1","content":"sunny 21C"}]}`
	r = e.do("POST", "/openai/v1/chat/completions", key, []byte(follow))
	if r.status != 200 || !strings.Contains(string(r.body), "echo: sunny 21C") || !strings.Contains(string(r.body), `"finish_reason":"stop"`) {
		t.Fatalf("tool result: %d %s", r.status, r.body)
	}
	_ = json.Unmarshal([]byte(last.Load().(string)), &sent)
	var msgs []map[string]json.RawMessage
	_ = json.Unmarshal(sent["messages"], &msgs)
	if len(msgs) != 3 || string(msgs[1]["content"]) != "null" || !strings.Contains(string(msgs[1]["tool_calls"]), `"call_1"`) || string(msgs[2]["tool_call_id"]) != `"call_1"` {
		t.Fatalf("messages not forwarded unchanged: %s", sent["messages"])
	}

	// bounds and shape
	many := strings.TrimSuffix(strings.Repeat(toolWeather+",", MaxChatTools+1), ",")
	big := `{"type":"function","function":{"name":"x","description":"` + strings.Repeat("a", MaxChatToolsBytes) + `"}}`
	for _, tc := range []struct{ name, body, want string }{
		{"too many tools", `{"model":"llm","messages":[{"role":"user","content":"x"}],"tools":[` + many + `]}`, "at most 128 tools"},
		{"tools too big", `{"model":"llm","messages":[{"role":"user","content":"x"}],"tools":[` + big + `]}`, "KiB"},
		{"tools not an array", `{"model":"llm","messages":[{"role":"user","content":"x"}],"tools":{"a":1}}`, "tools:"},
		{"tool without name", `{"model":"llm","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{}}]}`, "tools[0]"},
		{"tool message without id", `{"model":"llm","messages":[{"role":"tool","content":"x"}]}`, "tool_call_id"},
		{"tool_calls not an array", `{"model":"llm","messages":[{"role":"assistant","tool_calls":"x"}]}`, "messages[0].tool_calls"},
		{"tool call without name", `{"model":"llm","messages":[{"role":"assistant","tool_calls":[{"id":"a","function":{"arguments":"{}"}}]}]}`, "tool_calls[0]"},
		{"arguments not a string", `{"model":"llm","messages":[{"role":"assistant","tool_calls":[{"id":"a","function":{"name":"f","arguments":{"q":1}}}]}]}`, "tool_calls[0]"},
	} {
		if r := e.do("POST", "/openai/v1/chat/completions", key, []byte(tc.body)); r.status != 400 || !strings.Contains(string(r.body), tc.want) {
			t.Errorf("%s: %d %s", tc.name, r.status, r.body)
		}
	}
	if r := e.do("POST", "/openai/v1/chat/completions", key, []byte(`{"model":"llm","messages":[{"role":"user","content":"x"}],"tools":null}`)); r.status != 200 {
		t.Errorf("tools null: %d %s", r.status, r.body)
	}
	// sealed bodies stay refused on the OpenAI routes, tools or not (docs/E2E.md §6)
	if r := e.do("POST", "/openai/v1/chat/completions", key, []byte(toolAsk+`}`), "Content-Type", "application/aigw-sealed"); r.status != 415 {
		t.Errorf("sealed chat: %d %s", r.status, r.body)
	}
}

// An older node (no chat-stream) answers a tool call in one piece; the hub's synthesized stream gives every tool
// call its index, as streamed delta.tool_calls carry it.
func TestChatToolCallsSynthesizedStream(t *testing.T) {
	e := newEnv(t, nil)
	e.node("old", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("llm")}})
	key := e.key("app", "client", nil, 0)
	r := e.do("POST", "/openai/v1/chat/completions", key, []byte(toolAsk+`,"stream":true,"stream_options":{"include_usage":true}}`))
	names, ids, args, finish, indexed, done := toolStream(t, sseEvents(t, r))
	if names[0] != "get_weather" || ids[0] != "call_1" || args[0] != fakenode.ToolArgs("Lisbon") || finish != "tool_calls" || !indexed || !done {
		t.Fatalf("synthesized tool call: %v %v %v %q %v %v\n%s", names, ids, args, finish, indexed, done, r.body)
	}
}

// Tool definitions and tool calls count towards the hub's token estimate (used when the node reports no usage).
func TestChatEstimateCountsTools(t *testing.T) {
	plain, _ := jsonobj.Parse([]byte(`{"messages":[{"role":"user","content":"Lisbon"}]}`))
	withTools, _ := jsonobj.Parse([]byte(toolAsk + `}`))
	follow, _ := jsonobj.Parse([]byte(`{"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"c","type":"function","function":{"name":"get_weather","arguments":"` +
		strings.Repeat("x", 400) + `"}}]}]}`))
	p, wt, f := newChatEstimate(plain, 0), newChatEstimate(withTools, 0), newChatEstimate(follow, 0)
	if wt.prompt < p.prompt+int64(len(toolWeather))/4 || f.prompt < 100 {
		t.Fatalf("prompt estimates: plain %d, tools %d, tool_calls %d", p.prompt, wt.prompt, f.prompt)
	}
	p.delivered([]byte(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"get_weather","arguments":"` + strings.Repeat("y", 389) + `"}}]}}]}`))
	if u := p.usage(nil); u.OutputTokens != 100 {
		t.Fatalf("streamed tool call estimate: %+v", u)
	}
	one, _ := jsonobj.Parse([]byte(`{"choices":[{"message":{"content":null,"tool_calls":[{"function":{"name":"abcd","arguments":"` + strings.Repeat("z", 396) + `"}}]}}]}`))
	if u := newChatEstimate(plain, 0).usage(one); u.OutputTokens != 100 {
		t.Fatalf("one-piece tool call estimate: %+v", u)
	}
}
