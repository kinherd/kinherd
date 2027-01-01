// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coder/websocket"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

// A provider's stream without a usage part counts the hub's estimate against the key's token limit: the prompt and the
// text that was sent, also when the stream breaks off or the client leaves. A usage part replaces the estimate; of
// several the last one counts.
func TestProviderStreamWithoutUsageCounts(t *testing.T) {
	const prompt = 1000 // 4000 characters
	text := `data: {"choices":[{"index":0,"delta":{"content":"` + strings.Repeat("x", 400) + `"}}]}` + "\n\n"
	const usage, done = `data: {"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3}}` + "\n\n", "data: [DONE]\n\n"
	const zero = `"usage":{"prompt_tokens":0,"completion_tokens":0}}`
	total := func(n int) string {
		return strings.Replace(text, "]}\n", fmt.Sprintf(`],"usage":{"prompt_tokens":7,"completion_tokens":%d}}`, n-7)+"\n", 1)
	}
	text0 := strings.Replace(text, "]}\n", "],"+zero+"\n", 1)
	for _, c := range []struct {
		name  string
		parts []string
		end   string
		want  int64
	}{
		{"with usage", []string{text, usage, done}, "close", 10},
		{"usage before the cut", []string{text, usage}, "cut", 10},
		{"no usage", []string{text, text, done}, "close", prompt + 201},
		{"no usage, no [DONE]", []string{text}, "close", prompt + 101},
		{"usage that cannot be", []string{text, strings.Replace(usage, "7", "-7", 1), done}, "close", prompt + 101},
		{"0/0 at the end", []string{text, `data: {"choices":[],` + zero + "\n\n", done}, "close", prompt + 101},
		{"0/0 in each chunk", []string{text0, text0, done}, "close", prompt + 201},
		{"0/0 until the last chunk", []string{text0, usage, done}, "close", 10},
		{"the total so far in each chunk", []string{total(10), total(20), total(30), done}, "close", 30},
		{"the total so far, no [DONE]", []string{total(10), total(20), total(30)}, "close", 30},
		{"the total so far, then a cut", []string{total(10), total(20)}, "cut", 20},
		{"empty usage", []string{text, `data: {"choices":[],"usage":{}}` + "\n\n", done}, "close", prompt + 101},
		{"cut", []string{text, text}, "cut", prompt + 201},
		{"cut inside a line", []string{text, `data: {"choices":[{"ind`}, "cut", prompt + 101},
		{"timed out", []string{text}, "hang", prompt + 101},
		{"cut before the first text", []string{": hello\n\n"}, "cut", prompt + 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			url := streamProvider(t, c.parts, 0, c.end)
			e := newEnv(t, func(cf *config.Config) {
				cf.OpenAI.Providers = []config.Provider{{Name: "up", BaseURL: url + "/v1", TimeoutSec: 1}}
				cf.OpenAI.Models = map[string]config.Alias{"gpt": {Provider: "up", Model: "gpt"}}
			})
			_, key := e.adminKeyFor(store.HomeOwner, `{"name":"app","tpmLimit":10}`)
			chat := fmt.Appendf(nil, `{"model":"gpt","stream":true,"messages":[{"role":"user","content":%q}]}`, strings.Repeat("p", 4*prompt))
			if r := e.do("POST", "/openai/v1/chat/completions", key, chat); r.status != 200 {
				t.Fatalf("%d %s", r.status, r.body)
			}
			if n := e.srv.Auth().TokensLastMinute("app"); n != c.want {
				t.Fatalf("%d tokens counted, want %d", n, c.want)
			}
			if r := e.do("POST", "/openai/v1/chat/completions", key, chat); r.status != 429 || errCode(t, r) != "token_rate_limited" {
				t.Fatalf("the next request: %d %s", r.status, r.body)
			}
			m := string(e.do("GET", "/metrics", adminKey, nil).body)
			if est := strings.Contains(m, `aigateway_tokens_estimated_total{node="provider:up",kind="input"}`); est != (c.want >= prompt) {
				t.Errorf("marked as an estimate: %v\n%s", est, m)
			}
		})
	}
}

// A client that leaves pays for what it asked for: after the first text, and while the provider has not answered yet.
func TestProviderStreamClientGoneCounts(t *testing.T) {
	asked := make(chan struct{}, 1)
	silent := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		asked <- struct{}{}
		<-r.Context().Done()
	}))
	defer silent.Close()
	for _, c := range []struct {
		name, url string
		answers   bool
		want      int64
	}{{"after the first text", streamProvider(t, []string{aiChunk + "\n\n"}, 0, "hang"), true, 26}, {"before the answer", silent.URL, false, 25}} {
		t.Run(c.name, func(t *testing.T) {
			e := providerEnv(t, c.url, false)
			_, key := e.adminKeyFor(store.HomeOwner, `{"name":"gone","tpmLimit":1000}`)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			req, _ := http.NewRequestWithContext(ctx, "POST", e.ts.URL+"/openai/v1/chat/completions",
				strings.NewReader(`{"model":"gpt-4o-mini","stream":true,"messages":[{"role":"user","content":"`+strings.Repeat("p", 96)+`"}]}`))
			req.Header.Set("Authorization", "Bearer "+key)
			if !c.answers {
				go func() { <-asked; cancel() }()
			}
			res, err := http.DefaultClient.Do(req)
			if err == nil {
				_, _ = bufio.NewReader(res.Body).ReadString('\n')
				cancel()
				res.Body.Close()
			}
			if (err == nil) != c.answers {
				t.Fatalf("the hub answered: %v, want %v (%v)", err == nil, c.answers, err)
			}
			waitFor(t, "the estimate", func() bool { return e.srv.Auth().TokensLastMinute("gone") > 0 })
			if n := e.srv.Auth().TokensLastMinute("gone"); n != c.want {
				t.Fatalf("%d tokens counted, want %d", n, c.want)
			}
		})
	}
}

// An answer whose usage is the hub's estimate says so in every API; one with the node's report does not.
func TestEstimatedUsageIsMarked(t *testing.T) {
	e := newEnv(t, nil)
	for name, usage := range map[string]*protocol.Usage{"quiet": nil, "zero": {}} {
		e.node(name, fakenode.Options{Models: []protocol.Model{fakenode.ChatModel(name)}, Handle: func(*websocket.Conn, protocol.Run) (protocol.Result, bool) {
			return protocol.Result{Status: 200, Usage: usage, Body: json.RawMessage(`{"choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}]}`)}, true
		}})
	}
	e.node("exact", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("exact")}, Features: streaming})
	key := e.key("app", "client", nil, 0)
	keyOf := map[string]string{"quiet": key, "exact": key}
	_, keyOf["zero"] = e.adminKeyFor(store.HomeOwner, `{"name":"counted","tpmLimit":1000}`)
	const chat = `"messages":[{"role":"user","content":"hi"}]`
	for _, c := range []struct{ name, path, body string }{
		{"chat", "/openai/v1/chat/completions", chat},
		{"chat stream", "/openai/v1/chat/completions", chat + `,"stream":true,"stream_options":{"include_usage":true}`},
		{"responses", "/openai/v1/responses", `"input":"hi"`},
		{"responses stream", "/openai/v1/responses", `"input":"hi","stream":true`},
		{"messages", "/anthropic/v1/messages", chat + `,"max_tokens":9`},
		{"messages stream", "/anthropic/v1/messages", chat + `,"max_tokens":9,"stream":true`},
	} {
		for model, want := range map[string]bool{"quiet": true, "zero": true, "exact": false} {
			before := e.srv.Auth().TokensLastMinute("counted")
			r := e.do("POST", c.path, keyOf[model], []byte(`{"model":"`+model+`",`+c.body+`}`))
			if r.status != 200 || !strings.Contains(string(r.body), `"usage":{`) {
				t.Errorf("%s, %s: %d %s", c.name, model, r.status, r.body)
			}
			if got := strings.Contains(string(r.body), `"estimated":true`); got != want {
				t.Errorf("%s, %s: marked as an estimate: %v\n%s", c.name, model, got, r.body)
			}
			if n := e.srv.Auth().TokensLastMinute("counted") - before; model == "zero" && n != 16 { // openai.minChatTokens
				t.Errorf("%s: a report of 0/0 counted %d tokens, want the estimate, 16", c.name, n)
			}
		}
	}
	m := string(e.do("GET", "/metrics", adminKey, nil).body)
	if !strings.Contains(m, `aigateway_tokens_estimated_total{node="quiet",kind="output"}`) || strings.Contains(m, `aigateway_tokens_estimated_total{node="exact"`) {
		t.Errorf("metrics: %s", m)
	}
}
