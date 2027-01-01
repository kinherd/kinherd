// SPDX-License-Identifier: Apache-2.0

package apiconv

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func decode(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("not JSON: %s", b)
	}
	return m
}

func TestFromAnthropicFull(t *testing.T) {
	body := `{"model":"qwen","max_tokens":256,"stream":true,
	"system":[{"type":"text","text":"be brief","cache_control":{"type":"ephemeral"}},{"type":"text","text":"answer in English"}],
	"messages":[
	  {"role":"user","content":[{"type":"text","text":"what is this"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]},
	  {"role":"assistant","content":[{"type":"thinking","thinking":"hmm","signature":"x"},{"type":"text","text":"let me look"},{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{"q":"Lisbon"}}]},
	  {"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":"sunny"},{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"BBBB"}}]},{"type":"text","text":"and tomorrow?"}]},
	  {"role":"assistant","content":[{"type":"tool_use","id":"toolu_2","name":"get_weather","input":{}}]},
	  {"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_2","content":"timeout","is_error":true}]}
	],
	"tools":[{"name":"get_weather","description":"weather","input_schema":{"type":"object","properties":{"q":{"type":"string"}}}}],
	"tool_choice":{"type":"any","disable_parallel_tool_use":true},
	"stop_sequences":["END"],"temperature":0.2,"top_p":0.9,"top_k":40,"metadata":{"user_id":"u-1"},"thinking":{"type":"enabled","budget_tokens":1024}}`
	req, err := FromAnthropic([]byte(body), true)
	if err != nil {
		t.Fatal(err)
	}
	if req.Model != "qwen" || !req.Stream {
		t.Fatalf("model/stream %+v", req)
	}
	got := decode(t, req.Chat)
	want := decode(t, []byte(`{"model":"qwen","max_tokens":256,
	"messages":[
	  {"role":"system","content":"be brief\n\nanswer in English"},
	  {"role":"user","content":[{"type":"text","text":"what is this"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]},
	  {"role":"assistant","content":"let me look","tool_calls":[{"id":"toolu_1","type":"function","function":{"name":"get_weather","arguments":"{\"q\":\"Lisbon\"}"}}]},
	  {"role":"tool","tool_call_id":"toolu_1","content":"sunny"},
	  {"role":"user","content":[{"type":"text","text":"Images returned by tool call toolu_1:"},{"type":"image_url","image_url":{"url":"data:image/jpeg;base64,BBBB"}},{"type":"text","text":"and tomorrow?"}]},
	  {"role":"assistant","content":null,"tool_calls":[{"id":"toolu_2","type":"function","function":{"name":"get_weather","arguments":"{}"}}]},
	  {"role":"tool","tool_call_id":"toolu_2","content":"Error: timeout"}
	],
	"tools":[{"type":"function","function":{"name":"get_weather","description":"weather","parameters":{"type":"object","properties":{"q":{"type":"string"}}}}}],
	"tool_choice":"required","parallel_tool_calls":false,"stop":["END"],"temperature":0.2,"top_p":0.9,"user":"u-1"}`))
	if !reflect.DeepEqual(got, want) {
		g, _ := json.MarshalIndent(got, "", " ")
		t.Fatalf("translated:\n%s", g)
	}
}

func TestFromAnthropicSimpleAndChoices(t *testing.T) {
	req, err := FromAnthropic([]byte(`{"model":"m","max_tokens":10,"system":"sys","messages":[{"role":"user","content":"hi"}]}`), true)
	if err != nil {
		t.Fatal(err)
	}
	if string(req.Chat) != `{"max_tokens":10,"messages":[{"role":"system","content":"sys"},{"role":"user","content":"hi"}],"model":"m"}` || req.Stream {
		t.Fatalf("simple: %s", req.Chat)
	}
	for in, want := range map[string]string{
		`{"type":"auto"}`:            `"auto"`,
		`{"type":"none"}`:            `"none"`,
		`{"type":"tool","name":"f"}`: `{"function":{"name":"f"},"type":"function"}`,
	} {
		req, err := FromAnthropic([]byte(`{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"x"}],"tool_choice":`+in+`}`), true)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]json.RawMessage
		_ = json.Unmarshal(req.Chat, &m)
		if string(m["tool_choice"]) != want {
			t.Errorf("tool_choice %s -> %s", in, m["tool_choice"])
		}
	}
	// count_tokens: max_tokens is optional
	if _, err := FromAnthropic([]byte(`{"model":"m","messages":[{"role":"user","content":"x"}]}`), false); err != nil {
		t.Fatal(err)
	}
}

func TestFromAnthropicRefusals(t *testing.T) {
	msg := `"messages":[{"role":"user","content":"x"}]`
	for _, tc := range []struct{ name, body, want string }{
		{"not json", `{`, "JSON object"},
		{"no model", `{"max_tokens":1,` + msg + `}`, "model: required"},
		{"no max_tokens", `{"model":"m",` + msg + `}`, "max_tokens: required"},
		{"bad max_tokens", `{"model":"m","max_tokens":0,` + msg + `}`, "max_tokens: a positive"},
		{"no messages", `{"model":"m","max_tokens":1}`, "messages: required"},
		{"empty messages", `{"model":"m","max_tokens":1,"messages":[]}`, "must not be empty"},
		{"bad role", `{"model":"m","max_tokens":1,"messages":[{"role":"system","content":"x"}]}`, "role"},
		{"url image", `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"url","url":"https://x/a.png"}}]}]}`, "not fetched"},
		{"document", `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":[{"type":"document","source":{}}]}]}`, "not supported"},
		{"server tool", `{"model":"m","max_tokens":1,` + msg + `,"tools":[{"type":"web_search_20250305","name":"web_search"}]}`, "server tool"},
		{"tool no name", `{"model":"m","max_tokens":1,` + msg + `,"tools":[{"input_schema":{}}]}`, "tools[0].name"},
		{"bad tool_choice", `{"model":"m","max_tokens":1,` + msg + `,"tool_choice":{"type":"sometimes"}}`, "tool_choice.type"},
		{"tool_use no id", `{"model":"m","max_tokens":1,"messages":[{"role":"assistant","content":[{"type":"tool_use","name":"f"}]}]}`, "needs id"},
		{"tool_result no id", `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":[{"type":"tool_result","content":"x"}]}]}`, "tool_use_id"},
		{"bad stop", `{"model":"m","max_tokens":1,` + msg + `,"stop_sequences":"x"}`, "stop_sequences"},
		{"bad stream", `{"model":"m","max_tokens":1,` + msg + `,"stream":"yes"}`, "stream"},
		{"bad system", `{"model":"m","max_tokens":1,` + msg + `,"system":[{"type":"image"}]}`, "system[0]"},
	} {
		_, err := FromAnthropic([]byte(tc.body), true)
		var e *Error
		if err == nil || !errors.As(err, &e) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func TestToAnthropic(t *testing.T) {
	cases := []struct{ name, completion, want string }{
		{"text", `{"choices":[{"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}]}`,
			`{"content":[{"text":"hello","type":"text"}],"id":"msg_1","model":"m","role":"assistant","stop_reason":"end_turn","stop_sequence":null,"type":"message","usage":{"input_tokens":3,"output_tokens":2}}`},
		{"length", `{"choices":[{"message":{"content":"hel"},"finish_reason":"length"}]}`,
			`{"content":[{"text":"hel","type":"text"}],"id":"msg_1","model":"m","role":"assistant","stop_reason":"max_tokens","stop_sequence":null,"type":"message","usage":{"input_tokens":3,"output_tokens":2}}`},
		{"stop word known", `{"choices":[{"message":{"content":"a"},"finish_reason":"stop","stop_sequence":"END"}]}`,
			`{"content":[{"text":"a","type":"text"}],"id":"msg_1","model":"m","role":"assistant","stop_reason":"stop_sequence","stop_sequence":"END","type":"message","usage":{"input_tokens":3,"output_tokens":2}}`},
		{"tool", `{"choices":[{"message":{"content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"f","arguments":"{\"q\": 1}"}},{"type":"function","function":{"name":"g","arguments":"not json"}}]},"finish_reason":"tool_calls"}]}`,
			`{"content":[{"id":"call_1","input":{"q":1},"name":"f","type":"tool_use"},{"id":"toolu_1_1","input":{"raw":"not json"},"name":"g","type":"tool_use"}],"id":"msg_1","model":"m","role":"assistant","stop_reason":"tool_use","stop_sequence":null,"type":"message","usage":{"input_tokens":3,"output_tokens":2}}`},
		{"tool without finish_reason", `{"choices":[{"message":{"tool_calls":[{"id":"call_1","type":"function","function":{"name":"f","arguments":"{}"}}]}}]}`,
			`{"content":[{"id":"call_1","input":{},"name":"f","type":"tool_use"}],"id":"msg_1","model":"m","role":"assistant","stop_reason":"tool_use","stop_sequence":null,"type":"message","usage":{"input_tokens":3,"output_tokens":2}}`},
		{"no choices", `{"choices":[]}`,
			`{"content":[],"id":"msg_1","model":"m","role":"assistant","stop_reason":"end_turn","stop_sequence":null,"type":"message","usage":{"input_tokens":3,"output_tokens":2}}`},
	}
	for _, tc := range cases {
		b, err := ToAnthropic([]byte(tc.completion), "msg_1", "m", Usage{Input: 3, Output: 2})
		if err != nil || string(b) != tc.want {
			t.Errorf("%s: %v\n got %s\nwant %s", tc.name, err, b, tc.want)
		}
	}
	if _, err := ToAnthropic([]byte(`nope`), "msg_1", "m", Usage{}); err == nil {
		t.Error("bad completion accepted")
	}
}

type event struct {
	name string
	data map[string]any
}

func collect(t *testing.T) (Emit, *[]event) {
	var evs []event
	return func(name string, data []byte) error {
		var m map[string]any
		if err := json.Unmarshal(data, &m); err != nil {
			t.Fatalf("event %s not JSON: %s", name, data)
		}
		evs = append(evs, event{name, m})
		return nil
	}, &evs
}

func names(evs []event) string {
	var n []string
	for _, e := range evs {
		n = append(n, e.name)
	}
	return strings.Join(n, ",")
}

func chunkJSON(delta string, finish string) []byte {
	f := "null"
	if finish != "" {
		f = `"` + finish + `"`
	}
	return []byte(`{"object":"chat.completion.chunk","choices":[{"index":0,"delta":` + delta + `,"finish_reason":` + f + `}]}`)
}

func TestAnthropicStreamText(t *testing.T) {
	emit, evs := collect(t)
	s := NewAnthropicStream("msg_1", "m", 12, emit)
	for _, c := range [][]byte{chunkJSON(`{"role":"assistant","content":"Hel"}`, ""), chunkJSON(`{"content":"lo"}`, ""), chunkJSON(`{}`, "stop"), []byte("not json")} {
		if err := s.Chunk(c); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.End(Usage{Input: 10, Output: 2}); err != nil {
		t.Fatal(err)
	}
	_ = s.End(Usage{}) // a second End is a no-op
	if got := names(*evs); got != "message_start,ping,content_block_start,content_block_delta,content_block_delta,content_block_stop,message_delta,message_stop" {
		t.Fatalf("events %s", got)
	}
	e := *evs
	if m := e[0].data["message"].(map[string]any); m["id"] != "msg_1" || m["model"] != "m" || m["usage"].(map[string]any)["input_tokens"] != float64(12) || e[0].data["type"] != "message_start" {
		t.Fatalf("message_start %v", e[0].data)
	}
	if d := e[3].data["delta"].(map[string]any); d["type"] != "text_delta" || d["text"] != "Hel" || e[3].data["index"] != float64(0) {
		t.Fatalf("delta %v", e[3].data)
	}
	md := e[6].data
	if md["delta"].(map[string]any)["stop_reason"] != "end_turn" || md["usage"].(map[string]any)["output_tokens"] != float64(2) || md["usage"].(map[string]any)["input_tokens"] != float64(10) {
		t.Fatalf("message_delta %v", md)
	}
}

func TestAnthropicStreamToolUse(t *testing.T) {
	emit, evs := collect(t)
	s := NewAnthropicStream("msg_1", "m", 1, emit)
	for _, c := range [][]byte{
		chunkJSON(`{"content":"Checking."}`, ""),
		chunkJSON(`{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"f","arguments":""}}]}`, ""),
		chunkJSON(`{"tool_calls":[{"index":0,"function":{"arguments":"{\"q\":"}}]}`, ""),
		chunkJSON(`{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]}`, ""),
		chunkJSON(`{"tool_calls":[{"index":1,"function":{"name":"g","arguments":"{}"}}]}`, ""),
		chunkJSON(`{}`, "tool_calls"),
	} {
		if err := s.Chunk(c); err != nil {
			t.Fatal(err)
		}
	}
	_ = s.End(Usage{Input: 1, Output: 5})
	want := "message_start,ping,content_block_start,content_block_delta,content_block_stop," +
		"content_block_start,content_block_delta,content_block_delta,content_block_stop," +
		"content_block_start,content_block_delta,content_block_stop,message_delta,message_stop"
	if got := names(*evs); got != want {
		t.Fatalf("events %s", got)
	}
	e := *evs
	if cb := e[5].data["content_block"].(map[string]any); cb["type"] != "tool_use" || cb["id"] != "call_1" || cb["name"] != "f" || e[5].data["index"] != float64(1) {
		t.Fatalf("tool start %v", e[5].data)
	}
	var args string
	for _, i := range []int{6, 7} {
		d := e[i].data["delta"].(map[string]any)
		if d["type"] != "input_json_delta" {
			t.Fatalf("delta %v", d)
		}
		args += d["partial_json"].(string)
	}
	if args != `{"q":1}` {
		t.Fatalf("args %q", args)
	}
	if cb := e[9].data["content_block"].(map[string]any); cb["id"] != "toolu_1_1" || cb["name"] != "g" || e[9].data["index"] != float64(2) {
		t.Fatalf("second tool %v", e[9].data)
	}
	if e[12].data["delta"].(map[string]any)["stop_reason"] != "tool_use" {
		t.Fatalf("stop %v", e[12].data)
	}
}

// Tool calls mean tool_use, also when the node names no finish_reason or "stop", and when text follows them.
func TestAnthropicStreamToolUseWithoutFinish(t *testing.T) {
	for _, finish := range []string{"", "stop"} {
		for _, after := range []string{"", "done"} {
			emit, evs := collect(t)
			s := NewAnthropicStream("msg_1", "m", 1, emit)
			_ = s.Chunk(chunkJSON(`{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"f","arguments":"{}"}}]}`, ""))
			_ = s.Chunk(chunkJSON(`{"content":"`+after+`"}`, finish))
			_ = s.End(Usage{Input: 1, Output: 5})
			if e := *evs; e[len(e)-2].data["delta"].(map[string]any)["stop_reason"] != "tool_use" {
				t.Errorf("finish_reason %q, text after the call %q: %v", finish, after, e[len(e)-2].data)
			}
		}
	}
}

func TestAnthropicStreamEmptyAndFail(t *testing.T) {
	emit, evs := collect(t)
	s := NewAnthropicStream("msg_1", "m", 1, emit)
	_ = s.End(Usage{Input: 1, Output: 0})
	if got := names(*evs); got != "message_start,ping,message_delta,message_stop" {
		t.Fatalf("empty stream %s", got)
	}
	emit, evs = collect(t)
	s = NewAnthropicStream("msg_1", "m", 1, emit)
	_ = s.Chunk(chunkJSON(`{"content":"a"}`, ""))
	_ = s.Fail([]byte(`{"type":"error","error":{"type":"api_error","message":"lost"}}`))
	_ = s.End(Usage{}) // after a failure nothing more is sent
	if got := names(*evs); got != "message_start,ping,content_block_start,content_block_delta,error" {
		t.Fatalf("failed stream %s", got)
	}
	// an emit error stops the translator
	s = NewAnthropicStream("msg_1", "m", 1, func(string, []byte) error { return errors.New("gone") })
	if s.Chunk(chunkJSON(`{"content":"a"}`, "")) == nil {
		t.Fatal("emit error not returned")
	}
}

func TestStopReason(t *testing.T) {
	for _, tc := range [][3]string{{"stop", "", "end_turn"}, {"", "", "end_turn"}, {"length", "", "max_tokens"}, {"tool_calls", "", "tool_use"},
		{"stop", "END", "stop_sequence"}, {"content_filter", "", "refusal"}} {
		if got := StopReason(tc[0], tc[1]); got != tc[2] {
			t.Errorf("%v: %s", tc, got)
		}
	}
}
