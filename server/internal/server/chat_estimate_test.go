// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/jsonobj"
)

// What of an answer counts towards the hub's estimate: the text, never role, names or ids. Each row is a stream's delta
// and a whole answer's message alike.
func TestChatEstimateOfAnAnswer(t *testing.T) {
	x := strings.Repeat("x", 400) // 100 tokens
	for _, c := range []struct {
		name, delta string
		want        int64
	}{
		{"content", `{"content":"` + x + `"}`, 100},
		{"reasoning_content", `{"reasoning_content":"` + x + `"}`, 100},
		{"reasoning", `{"reasoning":"` + x + `"}`, 100},
		{"the same reasoning under both names", `{"reasoning":"` + x + `","reasoning_content":"` + x + `"}`, 100},
		{"refusal", `{"refusal":"` + x + `"}`, 100},
		{"arguments of tool calls", `{"tool_calls":[{"index":0,"function":{"arguments":"` + x + `"}},{"index":1,"function":{"arguments":"` + x + `"}}]}`, 200},
		{"arguments of a function call", `{"function_call":{"arguments":"` + x + `"}}`, 100},
		{"all", `{"content":"` + x + `","reasoning":"` + x + `","refusal":"` + x + `","function_call":{"arguments":"` + x + `"}}`, 400},
		{"role", `{"role":"` + x + `","content":""}`, 0},
		{"names and ids", `{"name":"` + x + `","tool_calls":[{"index":0,"id":"` + x + `","type":"function","function":{"name":"` + x + `"}}],"function_call":{"name":"` + x + `"}}`, 0},
		{"null", `{"content":null,"reasoning_content":null,"refusal":null,"tool_calls":null,"function_call":null}`, 0},
		{"a field of another type next to text", `{"content":"` + x + `","reasoning":{"effort":"low"},"refusal":false,"tool_calls":"none"}`, 100},
	} {
		prompt, _ := jsonobj.Parse([]byte(`{"messages":[]}`))
		e := newChatEstimate(prompt, 0)
		e.delivered([]byte(`{"id":"` + x + `","model":"m","choices":[{"index":0,"delta":` + c.delta + `}]}`))
		if u := e.usage(nil); u.OutputTokens != c.want {
			t.Errorf("delta, %s: %d tokens, want %d", c.name, u.OutputTokens, c.want)
		}
		whole, _ := jsonobj.Parse([]byte(`{"choices":[{"index":0,"message":` + c.delta + `}]}`))
		if u := newChatEstimate(prompt, 0).usage(whole); u.OutputTokens != c.want {
			t.Errorf("message, %s: %d tokens, want %d", c.name, u.OutputTokens, c.want)
		}
	}
}

// What of a request counts: everything that becomes part of the prompt, inline data like an image.
func TestChatEstimateOfAPrompt(t *testing.T) {
	x, data := strings.Repeat("x", 4000), strings.Repeat("QUJD", 250_000) // 1000 tokens; a million characters of base64
	jpeg := "/9j/" + data                                                 // starts as a JPEG does
	part := func(p string) string { return `{"messages":[{"role":"user","content":[` + p + `]}]}` }
	for _, c := range []struct {
		name, body string
		min, max   int64 // the JSON around a part may count, up to 30 tokens
	}{
		{"text", `{"messages":[{"role":"user","content":"` + x + `"}]}`, 1001, 1001},
		{"text part", part(`{"type":"text","text":"` + x + `"}`), 1001, 1001},
		{"image", part(`{"type":"image_url","image_url":{"url":"data:image/png;base64,` + data + `"}}`), 257, 257},
		{"image without a label", part(`{"type":"image_url","image_url":{"url":"data:;base64,` + jpeg + `"}}`), 257, 257},
		{"image with a general label", part(`{"type":"image_url","image_url":{"url":"data:application/octet-stream;base64,` + jpeg + `"}}`), 257, 257},
		{"image with a wrong label, a string", part(`{"type":"image_url","image_url":"data:text/plain;base64,` + jpeg + `"}`), 257, 257},
		{"image by its address", part(`{"type":"image_url","image_url":{"url":"https://example.com/` + x + `"}}`), 257, 257},
		{"video by its address", part(`{"type":"video_url","video_url":{"url":"http://example.com/` + x + `"}}`), 257, 290},
		{"file by id", part(`{"type":"file","file":{"file_id":"` + x + `"}}`), 1001, 1030},
		{"picture as a file", part(`{"type":"file","file":{"filename":"a.png","file_data":"data:image/png;base64,` + data + `"}}`), 257, 290},
		{"input_audio", part(`{"type":"input_audio","input_audio":{"data":"` + data + `","format":"wav"}}`), 257, 290},
		{"input_audio as a data URL", part(`{"type":"input_audio","input_audio":{"data":"data:audio/mp3;base64,` + data + `","format":"mp3"}}`), 257, 290},
		{"input_audio as a data URL without a label", part(`{"type":"input_audio","input_audio":{"data":"data:;base64,` + data + `","format":"mp3"}}`), 257, 290},
		{"sound without a label", part(`{"type":"audio_url","audio_url":{"url":"data:;base64,` + data + `"}}`), 257, 290},
		{"video with a general label", part(`{"type":"video_url","video_url":{"url":"data:application/octet-stream;base64,` + data + `"}}`), 257, 290},
		{"video, inline", part(`{"type":"video_url","video_url":{"url":"data:video/mp4;base64,` + data + `"}}`), 257, 290},
		{"another part with text and an image", part(`{"type":"document","text":"` + x + `","image_url":{"url":"data:image/png;base64,` + data + `"}}`), 1257, 1290},
		{"tool calls of a message", `{"messages":[{"role":"assistant","tool_calls":[{"function":{"name":"f","arguments":"` + x + `"}}]}]}`, 1001, 1002},
		{"function call of a message", `{"messages":[{"role":"assistant","function_call":{"name":"f","arguments":"` + x + `"}}]}`, 1001, 1002},
		{"tools", `{"messages":[],"tools":[{"type":"function","function":{"name":"f","description":"` + x + `"}}]}`, 1000, 1030},
		{"functions", `{"messages":[],"functions":[{"name":"f","description":"` + x + `"}]}`, 1000, 1030},
		{"response_format", `{"messages":[],"response_format":{"type":"json_schema","json_schema":{"name":"` + x + `"}}}`, 1000, 1030},
		{"null", `{"messages":[],"tools":null,"functions":null,"response_format":null}`, 0, 0},
		{"fields that are no prompt", `{"messages":[],"user":"` + x + `","metadata":{"a":"` + x + `"}}`, 0, 0},
	} {
		o, err := jsonobj.Parse([]byte(c.body))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if n := newChatEstimate(o, 0).prompt; n < c.min || n > c.max {
			t.Errorf("%s: %d tokens, want %d to %d", c.name, n, c.min, c.max)
		}
	}
}

// A client cannot make the text of its prompt small: not with a second field whose name differs in case only, and not by
// sending text as if it were a file. Each row holds 40,000 characters, 10,000 tokens.
func TestChatEstimateCountsTextUnderEveryName(t *testing.T) {
	x := strings.Repeat("some text ", 4000)
	b64 := base64.StdEncoding.EncodeToString([]byte(x))
	message := func(m string) string { return `{"messages":[{"role":"user",` + m + `}]}` }
	part := func(p string) string { return message(`"content":[` + p + `]`) }
	for name, body := range map[string]string{
		"Content":                       message(`"content":"` + x + `","Content":"x"`),
		"Text":                          part(`{"type":"text","text":"` + x + `","Text":"x"}`),
		"Type":                          part(`{"type":"text","text":"` + x + `","Type":"image_url"}`),
		"Tool_Calls":                    message(`"tool_calls":[{"function":{"name":"f","arguments":"` + x + `"}}],"Tool_Calls":[]`),
		"Function":                      message(`"tool_calls":[{"function":{"name":"f","arguments":"` + x + `"},"Function":{"arguments":""}}]`),
		"Arguments":                     message(`"tool_calls":[{"function":{"name":"f","arguments":"` + x + `","Arguments":""}}]`),
		"Function_Call":                 message(`"function_call":{"name":"f","arguments":"` + x + `"},"Function_Call":{}`),
		"arguments that are no string":  message(`"tool_calls":[{"function":{"name":"f","arguments":{"q":"` + x + `"}}}]`),
		"content that is no list":       message(`"content":{"type":"text","text":"` + x + `"}`),
		"text like a data URL":          part(`{"type":"input_text","text":"data:image/png;base64,` + x + `"}`),
		"title like a data URL":         part(`{"type":"document","title":"data:` + x + `"}`),
		"data of a document":            part(`{"type":"document","source":{"type":"text","data":"` + x + `"}}`),
		"text next to an image":         part(`{"type":"image_url","text":"` + x + `","image_url":{"url":"data:image/png;base64,QUJD"}}`),
		"text in the place of an image": part(`{"type":"image_url","image_url":{"url":"` + x + `"}}`),
		"text in the place of sound":    part(`{"type":"input_audio","input_audio":{"data":"` + x + `","format":"wav"}}`),
		"text labelled as a picture":    part(`{"type":"image_url","image_url":{"url":"data:image/png;base64,` + x + `"}}`),
		"text labelled as sound":        part(`{"type":"input_audio","input_audio":{"data":"data:audio/mp3;base64,` + x + `","format":"mp3"}}`),
		"text file as an image":         part(`{"type":"image_url","image_url":{"url":"data:;base64,` + b64 + `"}}`),
		"document as an image":          part(`{"type":"image_url","image_url":{"url":"data:application/pdf;base64,` + b64 + `"}}`),
		"file, plain":                   part(`{"type":"file","file":{"filename":"a.txt","file_data":"` + x + `"}}`),
		"text file":                     part(`{"type":"file","file":{"filename":"a.txt","file_data":"data:text/plain;base64,` + b64 + `"}}`),
		"document":                      part(`{"type":"file","file":{"filename":"a.pdf","file_data":"data:application/pdf;base64,` + b64 + `"}}`),
	} {
		o, err := jsonobj.Parse([]byte(body))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if n := newChatEstimate(o, 0).prompt; n < 10_000 || n > 10_300 {
			t.Errorf("%s: %d tokens, want 10000 to 10300", name, n)
		}
	}
}

// The estimate of a prompt of many small values takes memory in proportion to its JSON, not that of a tree of them.
func TestChatEstimateMemory(t *testing.T) {
	const size = 2 << 20
	many := func(v string) string { return v + strings.Repeat(","+v, size/(len(v)+1)) }
	for name, body := range map[string]string{
		"values nobody reads": `{"messages":[{"role":"user","content":[{"type":"text","text":"x","z":[` + many(`{"a":0}`) + `]}]}]}`,
		"lists":               `{"messages":[{"role":"user","content":[` + many(`[]`) + `]}]}`,
		"parts":               `{"messages":[{"role":"user","content":[` + many(`{"type":"text"}`) + `]}]}`,
		"messages":            `{"messages":[` + many(`{"a":0}`) + `]}`,
	} {
		o, err := jsonobj.Parse([]byte(body))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if x := allocated(func() { newChatEstimate(o, 0) }) / size; x > 10 {
			t.Errorf("%s: %d times the size of the body", name, x)
		}
	}
}

// The check of the messages takes memory in proportion to their JSON too, whether many objects or many fields.
func TestChatCheckMemory(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector changes what is allocated")
	}
	const size = 2 << 20
	many := func(v string) string { return v + strings.Repeat(","+v, size/(len(v)+1)) }
	var fields strings.Builder
	for i := 0; fields.Len() < size; i++ {
		fmt.Fprintf(&fields, `"%x":0,`, i)
	}
	for name, messages := range map[string]string{
		"messages":            `[` + many(`{"role":"u"}`) + `]`,
		"parts":               `[{"role":"user","content":[` + many(`{"type":"text"}`) + `]}]`,
		"fields of a message": `[{` + fields.String() + `"role":"user","content":"x"}]`,
		"fields of a part":    `[{"role":"user","content":[{` + fields.String() + `"type":"text","text":"x"}]}]`,
	} {
		var err error
		if x := allocated(func() { err = checkChatMessages(json.RawMessage(messages)) }) / size; x > 12 {
			t.Errorf("%s: %d times the size of the messages", name, x)
		}
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// What is no list, or holds something else than objects, is refused with the text that says so.
func TestChatCheckOfLists(t *testing.T) {
	const list, role = "messages: required, an array of {role, content}", "messages[0].role: required"
	const empty, parts = "messages: must not be empty", "messages[0].content: a string or an array of content parts"
	const typ = `messages[0].content[0].type: "" is not supported (use "text" or "image_url")`
	content := func(c string) string { return `[{"role":"user","content":` + c + `}]` }
	for messages, want := range map[string]string{
		``: list, `{}`: list, `"x"`: list, `1`: list, `[1]`: list, `[{"role":"user"},[]]`: list,
		`null`: empty, ` [ ] `: empty, `[null]`: role, `[{}]`: role, `[{"Role":"user"}]`: role,
		content(`{}`): parts, content(`1`): parts, content(`["x"]`): parts, content(`[null]`): typ, content(`[{}]`): typ,
		content(`null`): "", content(`[]`): "", content(`"x"`): "", content(`[{"type":"text","text":"x"}]`): "",
	} {
		got := ""
		if err := checkChatMessages(json.RawMessage(messages)); err != nil {
			got = err.Error()
		}
		if got != want {
			t.Errorf("%s: %q, want %q", messages, got, want)
		}
	}
}

// allocated is the memory f takes in all, freed or not.
func allocated(f func()) uint64 {
	var a, b runtime.MemStats
	runtime.ReadMemStats(&a)
	f()
	runtime.ReadMemStats(&b)
	return b.TotalAlloc - a.TotalAlloc
}
