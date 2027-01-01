// SPDX-License-Identifier: Apache-2.0

package apiconv

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestFromResponsesFull(t *testing.T) {
	body := `{"model":"qwen","instructions":"be brief","stream":true,"store":true,"max_output_tokens":100,"temperature":0.5,"top_p":1,
	"input":[
	  {"role":"developer","content":"use metric"},
	  {"type":"message","role":"user","content":[{"type":"input_text","text":"weather?"},{"type":"input_image","image_url":"data:image/png;base64,AAAA"}]},
	  {"type":"reasoning","id":"rs_1","summary":[]},
	  {"type":"message","role":"assistant","content":[{"type":"output_text","text":"checking"}]},
	  {"type":"function_call","call_id":"call_1","name":"get_weather","arguments":"{\"q\":\"Lisbon\"}"},
	  {"type":"function_call","call_id":"call_2","name":"get_weather","arguments":"{\"q\":\"Porto\"}"},
	  {"type":"function_call_output","call_id":"call_1","output":"sunny"},
	  {"type":"function_call_output","call_id":"call_2","output":[{"type":"input_text","text":"rain"}]},
	  {"type":"function_call","call_id":"call_3","name":"f","arguments":"{}"}
	],
	"tools":[{"type":"function","name":"get_weather","description":"weather","parameters":{"type":"object"},"strict":true}],
	"tool_choice":{"type":"function","name":"get_weather"},"parallel_tool_calls":false,
	"text":{"format":{"type":"json_schema","name":"w","schema":{"type":"object"},"strict":true}},
	"metadata":{"a":"b"},"safety_identifier":"u-1","reasoning":{"effort":"low"}}`
	req, err := FromResponses([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if req.Model != "qwen" || !req.Stream {
		t.Fatalf("%+v", req)
	}
	got := decode(t, req.Chat)
	want := decode(t, []byte(`{"model":"qwen","max_tokens":100,"temperature":0.5,"top_p":1,
	"messages":[
	  {"role":"system","content":"be brief"},
	  {"role":"system","content":"use metric"},
	  {"role":"user","content":[{"type":"text","text":"weather?"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]},
	  {"role":"assistant","content":"checking","tool_calls":[
	    {"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"q\":\"Lisbon\"}"}},
	    {"id":"call_2","type":"function","function":{"name":"get_weather","arguments":"{\"q\":\"Porto\"}"}}]},
	  {"role":"tool","tool_call_id":"call_1","content":"sunny"},
	  {"role":"tool","tool_call_id":"call_2","content":"rain"},
	  {"role":"assistant","content":null,"tool_calls":[{"id":"call_3","type":"function","function":{"name":"f","arguments":"{}"}}]}
	],
	"tools":[{"type":"function","function":{"name":"get_weather","description":"weather","parameters":{"type":"object"},"strict":true}}],
	"tool_choice":{"type":"function","function":{"name":"get_weather"}},"parallel_tool_calls":false,
	"response_format":{"type":"json_schema","json_schema":{"name":"w","schema":{"type":"object"},"strict":true}},"user":"u-1"}`))
	if !reflect.DeepEqual(got, want) {
		g, _ := json.MarshalIndent(got, "", " ")
		t.Fatalf("translated:\n%s", g)
	}
	for _, k := range []string{"instructions", "tools", "tool_choice", "parallel_tool_calls", "max_output_tokens", "temperature", "top_p", "text", "metadata"} {
		if _, ok := req.Echo[k]; !ok {
			t.Errorf("echo misses %s", k)
		}
	}
	if _, ok := req.Echo["store"]; ok {
		t.Error("store echoed (it is always false)")
	}
}

func TestFromResponsesSimple(t *testing.T) {
	req, err := FromResponses([]byte(`{"model":"m","input":"hi"}`))
	if err != nil || string(req.Chat) != `{"messages":[{"role":"user","content":"hi"}],"model":"m"}` || req.Stream {
		t.Fatalf("%v %s", err, req.Chat)
	}
	req, err = FromResponses([]byte(`{"model":"m","input":"hi","text":{"format":{"type":"json_object"}},"tool_choice":"required","previous_response_id":null,"store":false}`))
	if err != nil || !strings.Contains(string(req.Chat), `"response_format":{"type":"json_object"}`) || !strings.Contains(string(req.Chat), `"tool_choice":"required"`) {
		t.Fatalf("%v %s", err, req.Chat)
	}
}

func TestFromResponsesRefusals(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"not json", `[`, "JSON object"},
		{"no model", `{"input":"x"}`, "model: required"},
		{"no input", `{"model":"m"}`, "input: required"},
		{"empty input", `{"model":"m","input":[]}`, "must not be empty"},
		{"previous response", `{"model":"m","input":"x","previous_response_id":"resp_1"}`, "previous_response_id"},
		{"conversation", `{"model":"m","input":"x","conversation":"conv_1"}`, "conversation"},
		{"background", `{"model":"m","input":"x","background":true}`, "background"},
		{"builtin tool", `{"model":"m","input":"x","tools":[{"type":"web_search"}]}`, "only \"function\""},
		{"tool no name", `{"model":"m","input":"x","tools":[{"type":"function"}]}`, "tools[0].name"},
		{"bad tool_choice", `{"model":"m","input":"x","tool_choice":"sometimes"}`, "tool_choice"},
		{"item reference", `{"model":"m","input":[{"type":"item_reference","id":"msg_1"}]}`, "item_reference"},
		{"unknown item", `{"model":"m","input":[{"type":"computer_call"}]}`, "not supported"},
		{"file image", `{"model":"m","input":[{"role":"user","content":[{"type":"input_image","file_id":"f"}]}]}`, "file_id"},
		{"input file", `{"model":"m","input":[{"role":"user","content":[{"type":"input_file"}]}]}`, "not supported"},
		{"bad role", `{"model":"m","input":[{"role":"tool","content":"x"}]}`, "role"},
		{"call no id", `{"model":"m","input":[{"type":"function_call","name":"f"}]}`, "call_id"},
		{"output no id", `{"model":"m","input":[{"type":"function_call_output","output":"x"}]}`, "call_id"},
		{"bad max", `{"model":"m","input":"x","max_output_tokens":-1}`, "max_output_tokens"},
		{"bad format", `{"model":"m","input":"x","text":{"format":{"type":"xml"}}}`, "text.format.type"},
		{"schema missing", `{"model":"m","input":"x","text":{"format":{"type":"json_schema","name":"n"}}}`, "schema"},
	} {
		_, err := FromResponses([]byte(tc.body))
		var e *Error
		if err == nil || !errors.As(err, &e) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func TestToResponse(t *testing.T) {
	echo := map[string]json.RawMessage{"instructions": json.RawMessage(`"be brief"`)}
	b, err := ToResponse([]byte(`{"choices":[{"message":{"content":"hi"},"finish_reason":"stop"}]}`), "resp_1", "m", 7, echo, Usage{Input: 3, Output: 1})
	if err != nil {
		t.Fatal(err)
	}
	r := decode(t, b)
	if r["object"] != "response" || r["id"] != "resp_1" || r["status"] != "completed" || r["store"] != false || r["instructions"] != "be brief" ||
		r["created_at"] != float64(7) || r["previous_response_id"] != nil {
		t.Fatalf("response %s", b)
	}
	out := r["output"].([]any)
	msg := out[0].(map[string]any)
	part := msg["content"].([]any)[0].(map[string]any)
	if len(out) != 1 || msg["type"] != "message" || msg["role"] != "assistant" || msg["id"] != "msg_1_0" || part["type"] != "output_text" || part["text"] != "hi" {
		t.Fatalf("output %s", b)
	}
	u := r["usage"].(map[string]any)
	if u["input_tokens"] != float64(3) || u["output_tokens"] != float64(1) || u["total_tokens"] != float64(4) {
		t.Fatalf("usage %v", u)
	}
	// tool calls and a cut answer
	b, _ = ToResponse([]byte(`{"choices":[{"message":{"content":"a","tool_calls":[{"id":"call_9","type":"function","function":{"name":"f","arguments":"{}"}},{"function":{"name":"g","arguments":"{\"x\":1}"}}]},"finish_reason":"length"}]}`),
		"resp_1", "m", 7, nil, Usage{})
	r = decode(t, b)
	out = r["output"].([]any)
	if len(out) != 3 || r["status"] != "incomplete" || r["incomplete_details"].(map[string]any)["reason"] != "max_output_tokens" {
		t.Fatalf("incomplete %s", b)
	}
	fc := out[1].(map[string]any)
	fc2 := out[2].(map[string]any)
	if fc["type"] != "function_call" || fc["call_id"] != "call_9" || fc["name"] != "f" || fc["arguments"] != "{}" || fc["id"] != "fc_1_1" ||
		fc2["call_id"] != "call_1_1" || fc2["arguments"] != `{"x":1}` {
		t.Fatalf("calls %s", b)
	}
}

func TestResponsesStreamTextAndTools(t *testing.T) {
	emit, evs := collect(t)
	s := NewResponsesStream("resp_1", "m", 7, nil, emit)
	for _, c := range [][]byte{
		chunkJSON(`{"role":"assistant","content":"Hel"}`, ""),
		chunkJSON(`{"content":"lo"}`, ""),
		chunkJSON(`{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"f","arguments":"{\"q\""}}]}`, ""),
		chunkJSON(`{"tool_calls":[{"index":0,"function":{"arguments":":1}"}}]}`, ""),
		chunkJSON(`{}`, "tool_calls"),
	} {
		if err := s.Chunk(c); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.End(Usage{Input: 4, Output: 6}); err != nil {
		t.Fatal(err)
	}
	want := "response.created,response.in_progress," +
		"response.output_item.added,response.content_part.added,response.output_text.delta,response.output_text.delta," +
		"response.output_text.done,response.content_part.done,response.output_item.done," +
		"response.output_item.added,response.function_call_arguments.delta,response.function_call_arguments.delta," +
		"response.function_call_arguments.done,response.output_item.done,response.completed"
	e := *evs
	if got := names(e); got != want {
		t.Fatalf("events %s", got)
	}
	for i, ev := range e {
		if ev.data["sequence_number"] != float64(i) || ev.data["type"] != ev.name {
			t.Fatalf("event %d: %v", i, ev.data)
		}
	}
	if r := e[0].data["response"].(map[string]any); r["status"] != "in_progress" || r["id"] != "resp_1" {
		t.Fatalf("created %v", r)
	}
	if e[6].data["text"] != "Hello" || e[4].data["item_id"] != "msg_1_0" || e[4].data["output_index"] != float64(0) {
		t.Fatalf("text done %v %v", e[6].data, e[4].data)
	}
	if it := e[9].data["item"].(map[string]any); it["type"] != "function_call" || it["call_id"] != "call_1" || it["name"] != "f" || e[9].data["output_index"] != float64(1) {
		t.Fatalf("call added %v", e[9].data)
	}
	if e[12].data["arguments"] != `{"q":1}` {
		t.Fatalf("args done %v", e[12].data)
	}
	r := e[14].data["response"].(map[string]any)
	out := r["output"].([]any)
	if r["status"] != "completed" || len(out) != 2 || r["usage"].(map[string]any)["total_tokens"] != float64(10) {
		t.Fatalf("completed %v", r)
	}
}

func TestResponsesStreamIncompleteAndFail(t *testing.T) {
	emit, evs := collect(t)
	s := NewResponsesStream("resp_1", "m", 7, nil, emit)
	_ = s.Chunk(chunkJSON(`{"content":"a"}`, "length"))
	_ = s.End(Usage{Input: 1, Output: 1})
	e := *evs
	if last := e[len(e)-1]; last.name != "response.incomplete" || last.data["response"].(map[string]any)["incomplete_details"].(map[string]any)["reason"] != "max_output_tokens" {
		t.Fatalf("incomplete %v", last)
	}
	emit, evs = collect(t)
	s = NewResponsesStream("resp_1", "m", 7, nil, emit)
	_ = s.Fail("timeout", "timed out")
	_ = s.End(Usage{})
	e = *evs
	if got := names(e); got != "response.created,response.in_progress,response.failed" {
		t.Fatalf("failed %s", got)
	}
	r := e[2].data["response"].(map[string]any)
	if r["status"] != "failed" || r["error"].(map[string]any)["code"] != "timeout" {
		t.Fatalf("failed response %v", r)
	}
}
