// SPDX-License-Identifier: Apache-2.0

package gates

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func call(name, args string) toolCall {
	var c toolCall
	c.Type, c.Function.Name, c.Function.Arguments = "function", name, argsText(args)
	return c
}

func ans(text string, calls ...toolCall) msg {
	return msg{Role: "assistant", Content: text, ToolCalls: calls}
}

func i64(v int64) *int64 { return &v }

func msgFromJSON(t *testing.T, s string) msg {
	var m msg
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// Strict scoring, as docs/RECIPES.md ("Task gate") describes it.
func TestScoreTask(t *testing.T) {
	light := TaskExpect{Kind: "call", Name: "set_temperature", Args: map[string]any{"area": "Living Room", "celsius": json.Number("21")}}
	state := TaskExpect{Kind: "call", Name: "get_state", Args: map[string]any{"entity": "the kitchen window"}, Fuzzy: []string{"entity"}}
	two := TaskExpect{Kind: "calls", Calls: []TaskCall{{Name: "light_off", Args: map[string]any{"area": "hall"}},
		{Name: "lock", Args: map[string]any{"door": "front", "locked": true}}}}
	for _, c := range []struct {
		name string
		e    TaskExpect
		m    msg
		want bool
	}{
		{"call", light, ans("", call("set_temperature", `{"area":" the living  room","celsius":21.0}`)), true},
		{"number as a string", light, ans("", call("set_temperature", `{"area":"living room","celsius":"21"}`)), true},
		{"wrong number", light, ans("", call("set_temperature", `{"area":"living room","celsius":22}`)), false},
		{"wrong tool", light, ans("", call("light_on", `{"area":"living room"}`)), false},
		{"missing argument", light, ans("", call("set_temperature", `{"area":"living room"}`)), false},
		{"extra argument is fine", light, ans("", call("set_temperature", `{"area":"living room","celsius":21,"mode":"heat"}`)), true},
		{"arguments as an object", light, msgFromJSON(t, `{"role":"assistant","content":null,"tool_calls":[{"type":"function","function":{"name":"set_temperature","arguments":{"area":"living room","celsius":21}}}]}`), true},
		{"no-break space", light, ans("", call("set_temperature", "{\"area\":\"living\u00a0room\",\"celsius\":21}")), true},
		{"true is 1", TaskExpect{Kind: "call", Name: "lock", Args: map[string]any{"locked": true}}, ans("", call("lock", `{"locked":1}`)), true},
		{"false is not 1", TaskExpect{Kind: "call", Name: "lock", Args: map[string]any{"locked": false}}, ans("", call("lock", `{"locked":1}`)), false},
		{"bad JSON", light, ans("", call("set_temperature", `{"area":`)), false},
		{"no call", light, ans("Done."), false},
		{"only the first call counts", light, ans("", call("light_on", `{}`), call("set_temperature", `{"area":"living room","celsius":21}`)), false},
		{"hex is not a number", TaskExpect{Kind: "call", Name: "t", Args: map[string]any{"n": json.Number("16")}}, ans("", call("t", `{"n":"0x10"}`)), false},
		{"bool from a string", two, ans("", call("lock", `{"door":"Front","locked":"true"}`), call("light_off", `{"area":"hall"}`)), true},
		{"fuzzy: key words", state, ans("", call("get_state", `{"entity":"kitchen window sensor"}`)), true},
		{"fuzzy: a word missing", state, ans("", call("get_state", `{"entity":"kitchen"}`)), false},
		{"calls: one missing", two, ans("", call("light_off", `{"area":"hall"}`)), false},
		{"calls: an extra call", two, ans("", call("light_off", `{"area":"hall"}`), call("lock", `{"door":"front","locked":true}`), call("light_on", `{}`)), false},
		{"calls: none expected", TaskExpect{Kind: "calls"}, ans("ok"), true},
		{"none", TaskExpect{Kind: "none"}, ans("I can't do that."), true},
		{"none, but a call", TaskExpect{Kind: "none"}, ans("", call("light_on", `{}`)), false},
		{"chat", TaskExpect{Kind: "chat", Refusal: "only help with"}, ans("Paris is the capital."), true},
		{"chat: refusal", TaskExpect{Kind: "chat", Refusal: "only help with"}, ans("I can Only help with your home."), false},
		{"chat: empty", TaskExpect{Kind: "chat"}, ans("  "), false},
		{"followup", TaskExpect{Kind: "followup", MustContain: []string{"18", "Lisbon"}}, ans("It is 18 °C in lisbon."), true},
		{"followup: a value missing", TaskExpect{Kind: "followup", MustContain: []string{"18", "Lisbon"}}, ans("It is 18 °C."), false},
		{"exact", TaskExpect{Kind: "exact", Text: "blue green"}, ans("Blue, green."), true},
		{"exact: more", TaskExpect{Kind: "exact", Text: "blue"}, ans("blue green"), false},
		{"reasoning", TaskExpect{Kind: "reasoning", Answer: i64(1234)}, ans("So 1,000 + 234 = 1,234"), true},
		{"reasoning: last number", TaskExpect{Kind: "reasoning", Answer: i64(12)}, ans("12 then 13"), false},
		{"reasoning: no number", TaskExpect{Kind: "reasoning", Answer: i64(12)}, ans("twelve"), false},
	} {
		if got := scoreTask(c.e, c.m); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

func TestReadTaskRows(t *testing.T) {
	good := `{"suite":"generic","messages":[{"role":"user","content":"hall light off"}],"tools":[{"type":"function"}],"maxTokens":200,"expect":{"kind":"call","name":"light_off","args":{"area":"hall"}}}

{"suite":"general","messages":[{"role":"user","content":"2+2?"}],"expect":{"kind":"reasoning","answer":4}}
`
	rows, err := ReadTaskRows(strings.NewReader(good))
	if err != nil || len(rows) != 2 || rows[0].MaxTokens != 200 || *rows[1].Expect.Answer != 4 {
		t.Fatalf("%v %+v", err, rows)
	}
	for name, line := range map[string]string{
		"empty":           "",
		"unknown field":   `{"suite":"a","messages":[{}],"expect":{"kind":"none"},"extra":1}`,
		"unknown kind":    `{"suite":"a","messages":[{}],"expect":{"kind":"vibes"}}`,
		"no suite":        `{"messages":[{}],"expect":{"kind":"none"}}`,
		"no messages":     `{"suite":"a","expect":{"kind":"none"}}`,
		"call no name":    `{"suite":"a","messages":[{}],"expect":{"kind":"call"}}`,
		"reasoning no n":  `{"suite":"a","messages":[{}],"expect":{"kind":"reasoning"}}`,
		"exact no text":   `{"suite":"a","messages":[{}],"expect":{"kind":"exact"}}`,
		"followup empty":  `{"suite":"a","messages":[{}],"expect":{"kind":"followup"}}`,
		"calls no name":   `{"suite":"a","messages":[{}],"expect":{"kind":"calls","calls":[{"args":{}}]}}`,
		"not JSON":        `{"suite":`,
		"answer not int":  `{"suite":"a","messages":[{}],"expect":{"kind":"reasoning","answer":1.5}}`,
		"two rows in one": `{"suite":"a","messages":[{}],"expect":{"kind":"none"}}{"suite":"b"}`,
	} {
		if _, err := ReadTaskRows(strings.NewReader(line)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestCheckTask(t *testing.T) {
	rows := []TaskRow{{Suite: "a"}, {Suite: "b"}}
	for name, min := range map[string]map[string]float64{
		"a suite without a floor": {"a": 0.9},
		"a floor without rows":    {"a": 0.9, "b": 0.9, "c": 0.5},
		"floor 0":                 {"a": 0, "b": 0.9},
		"floor above 1":           {"a": 93, "b": 0.9},
	} {
		if CheckTask(&TaskOptions{Rows: rows, Min: min}) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := CheckTask(&TaskOptions{Rows: rows, Min: map[string]float64{"a": 0.93, "b": 1}}); err != nil {
		t.Error(err)
	}
}

// The gate sends each row once (temperature 0, its tools, max tokens and the template kwargs) and passes only when
// every suite reaches its floor.
func TestTaskGate(t *testing.T) {
	rows := []TaskRow{
		{Suite: "generic", Messages: []map[string]any{{"role": "user", "content": "hall off"}}, Tools: []any{map[string]any{"type": "function"}},
			MaxTokens: 200, Expect: TaskExpect{Kind: "call", Name: "light_off", Args: map[string]any{"area": "hall"}}},
		{Suite: "generic", Messages: []map[string]any{{"role": "user", "content": "weather?"}}, Expect: TaskExpect{Kind: "none"}},
		{Suite: "general", Messages: []map[string]any{{"role": "user", "content": "2+2?"}}, Expect: TaskExpect{Kind: "reasoning", Answer: i64(4)}},
		{Suite: "general", Messages: []map[string]any{{"role": "user", "content": "say hi"}}, Expect: TaskExpect{Kind: "exact", Text: "hi"}},
	}
	var seen []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		json.NewDecoder(r.Body).Decode(&req)
		seen = append(seen, req)
		p := req["messages"].([]any)[0].(map[string]any)["content"]
		m := map[string]any{"role": "assistant", "content": "hello"} // "say hi": wrong
		switch p {
		case "hall off":
			m = map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"type": "function",
				"function": map[string]any{"name": "light_off", "arguments": `{"area":"Hall"}`}}}}
		case "weather?":
			m["content"] = "I can't check the weather."
		case "2+2?":
			m["content"] = "2 + 2 = 4"
		}
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": m, "finish_reason": "stop"}}})
	}))
	defer srv.Close()
	run := func(min map[string]float64) (*Record, bool, string) {
		r := &runner{Options{BaseURL: srv.URL + "/v1", Model: "m", Timeout: 10 * time.Second, Client: srv.Client(), Now: time.Now,
			Task: &TaskOptions{Rows: rows, Min: min, SHA256: "ab12", TemplateKwargs: map[string]any{"enable_thinking": false}}}}
		rec := &Record{}
		ok, detail := r.task(context.Background(), rec)
		return rec, ok, detail
	}
	rec, ok, detail := run(map[string]float64{"generic": 0.93, "general": 0.5})
	if !ok || detail != "general 1/2 = 50.0% (min 50.0%), generic 2/2 = 100.0% (min 93.0%)" {
		t.Errorf("%v %s", ok, detail)
	}
	if rec.Task == nil || rec.Task.FixtureSHA256 != "ab12" || len(rec.Task.Suites) != 2 || rec.Task.Suites[0].Acc != 0.5 || !rec.Task.Suites[1].Pass {
		t.Errorf("record %+v", rec.Task)
	}
	if len(seen) != 4 || seen[0]["max_tokens"] != float64(200) || seen[1]["max_tokens"] != float64(400) || seen[0]["temperature"] != float64(0) ||
		seen[0]["tools"] == nil || seen[1]["tools"] != nil || seen[0]["chat_template_kwargs"].(map[string]any)["enable_thinking"] != false {
		t.Errorf("requests %v", seen)
	}
	if _, ok, detail := run(map[string]float64{"generic": 0.93, "general": 0.93}); ok {
		t.Errorf("passed below a floor: %s", detail)
	}
	if _, ok, detail := run(map[string]float64{"generic": 0.93}); ok || !strings.Contains(detail, "no floor") {
		t.Errorf("a suite without a floor: %v %s", ok, detail)
	}
}

// Run adds the task gate as the seventh only when Options.Task is set.
func TestRunTaskGateOrder(t *testing.T) {
	f := &fakeAPI{}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	o := Options{BaseURL: srv.URL + "/v1", APIKey: "sk-test", Model: "qwen2.5-1.5b-instruct", ContextSize: 2048, Client: srv.Client()}
	if rec := Run(context.Background(), o); len(rec.Gates) != 6 || rec.Task != nil {
		t.Fatalf("without a task: %d gates", len(rec.Gates))
	}
	o.Task = &TaskOptions{Rows: []TaskRow{{Suite: "s", Messages: []map[string]any{{"role": "user", "content": "x"}}, Expect: TaskExpect{Kind: "none"}}},
		Min: map[string]float64{"s": 1}}
	rec := Run(context.Background(), o)
	if len(rec.Gates) != 7 || rec.Gates[6].Gate != Task || !rec.Gates[6].Pass || rec.Task == nil || !rec.OK() {
		t.Fatalf("with a task: %+v", rec.Gates)
	}
	if Names[len(Names)-1] != Speed || len(Names) != 6 {
		t.Errorf("Names changed: %v", Names)
	}
}

func TestLoadTask(t *testing.T) {
	d := t.TempDir()
	p := d + "/fixture.jsonl"
	body := `{"suite":"a","messages":[{"role":"user","content":"x"}],"expect":{"kind":"none"}}` + "\n"
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(body))
	pin := hex.EncodeToString(sum[:])
	o, err := LoadTask(p, pin, "a=0.93", `{"enable_thinking":false}`)
	if err != nil || o.SHA256 != pin || o.Min["a"] != 0.93 || o.TemplateKwargs["enable_thinking"] != false || len(o.Rows) != 1 {
		t.Fatalf("%v %+v", err, o)
	}
	for name, args := range map[string][3]string{
		"wrong pin":        {strings.Repeat("0", 64), "a=0.93", ""},
		"bad floor":        {pin, "a:0.93", ""},
		"floor twice":      {pin, "a=0.9,a=0.8", ""},
		"floor as percent": {pin, "a=93", ""},
		"no floor":         {pin, "b=0.9", ""},
		"kwargs not JSON":  {pin, "a=0.9", "{"},
		"kwargs an array":  {pin, "a=0.9", "[1]"},
	} {
		if _, err := LoadTask(p, args[0], args[1], args[2]); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
