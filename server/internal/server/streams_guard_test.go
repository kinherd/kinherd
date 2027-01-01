// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
)

const aiChunk = `data: {"choices":[{"index":0,"delta":{"content":"half"}}]}`

// streamProvider is an upstream that sends parts as an event stream, pausing before each but the first, and then ends
// as end says: "close" (a clean end), "cut" (the connection breaks) or "hang" (nothing more comes).
func streamProvider(t *testing.T, parts []string, pause time.Duration, end string) string {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		for i, p := range parts {
			if i > 0 {
				time.Sleep(pause)
			}
			_, _ = io.WriteString(w, p)
			_ = http.NewResponseController(w).Flush()
		}
		switch end {
		case "cut":
			time.Sleep(20 * time.Millisecond) // the parts arrive first
			panic(http.ErrAbortHandler)
		case "hang":
			<-r.Context().Done()
		}
	}))
	t.Cleanup(up.Close)
	return up.URL
}

// auditStatus waits for the audit entry of the newest request of model and returns its status.
func (e *env) auditStatus(model string) int {
	e.t.Helper()
	st := 0
	waitFor(e.t, "the audit entry of "+model, func() bool {
		es, _, err := e.st.AuditPage(1, 0, "", model)
		if err != nil || len(es) == 0 {
			return false
		}
		st = es[0].Status
		return true
	})
	return st
}

// A cloud provider's stream that breaks off ends in one error event of its own, whatever was cut, so the half answer
// cannot be taken for a complete one. After [DONE], and when the provider ends cleanly, there is none.
func TestProviderStreamCut(t *testing.T) {
	const full, done = aiChunk + "\n\n", "data: [DONE]\n\n"
	for _, c := range []struct {
		name, tail, end, want string
		status                int
	}{
		{"between events", "", "cut", "peer_unavailable", 502},
		{"inside a line", `data: {"choices":[{"ind`, "cut", "peer_unavailable", 502},
		{"before the blank line", aiChunk + "\n", "cut", "peer_unavailable", 502},
		{"timed out", "", "hang", "timeout", 504},
		{"timed out inside a line", `data: {"choi`, "hang", "timeout", 504},
		{"closed inside a line", `data: {"choices":[{"ind`, "close", "peer_unavailable", 502},
		{"closed before the blank line", aiChunk + "\n", "close", "peer_unavailable", 502},
		{"after [DONE]", done, "cut", "", 200},
		{"after [DONE] without a space", "data:[DONE]\n\n", "cut", "", 200},
		{"complete", done, "close", "", 200},
		{"complete without the last line end", "data: [DONE]", "close", "", 200},
		{"complete without [DONE]", "", "close", "", 200},
	} {
		t.Run(c.name, func(t *testing.T) {
			url := streamProvider(t, []string{full, c.tail}, 20*time.Millisecond, c.end)
			e := newEnv(t, func(cf *config.Config) {
				cf.OpenAI.Providers = []config.Provider{{Name: "up", BaseURL: url + "/v1", TimeoutSec: 1}}
				cf.OpenAI.Models = map[string]config.Alias{"gpt": {Provider: "up", Model: "gpt"}}
			})
			r := e.do("POST", "/openai/v1/chat/completions", e.key("app", "client", nil, 0), []byte(`{"model":"gpt","stream":true,"messages":[{"role":"user","content":"x"}]}`))
			events := strings.Split(strings.TrimSpace(string(r.body)), "\n\n")
			code := ""
			for i, ev := range events {
				var m struct{ Error struct{ Code string } }
				data, ok := strings.CutPrefix(ev, "data:")
				if data = strings.TrimSpace(data); !ok || data != "[DONE]" && json.Unmarshal([]byte(data), &m) != nil {
					t.Fatalf("event %d is not one line of JSON: %q", i, r.body)
				}
				if m.Error.Code != "" && i != len(events)-1 {
					t.Fatalf("events after the error: %q", r.body)
				}
				code = m.Error.Code
			}
			if r.status != 200 || code != c.want || !strings.HasPrefix(string(r.body), full) {
				t.Fatalf("%d, error %q, want %q: %q", r.status, code, c.want, r.body)
			}
			if st := e.auditStatus("gpt"); st != c.status {
				t.Fatalf("audit status %d, want %d", st, c.status)
			}
		})
	}
}

// A provider's answer in one piece that does not come, before its headers or in its body: 504 when it is too slow, 502
// when the provider breaks off, and 499 in the audit log when the caller left.
func TestProviderAnswerMissing(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if strings.Contains(string(b), "body") {
			_, _ = io.WriteString(w, `{"object":`)
			_ = http.NewResponseController(w).Flush()
		}
		if strings.Contains(string(b), "cut") {
			panic(http.ErrAbortHandler)
		}
		<-r.Context().Done()
	}))
	t.Cleanup(up.Close)
	for _, where := range []string{"headers", "body"} {
		for _, c := range []struct {
			what   string
			leaves bool
			status int
		}{{"slow", false, 504}, {"cut", false, 502}, {"left", true, 499}} {
			t.Run(where+" "+c.what, func(t *testing.T) {
				e := newEnv(t, func(cf *config.Config) {
					cf.OpenAI.Providers = []config.Provider{{Name: "up", BaseURL: up.URL, TimeoutSec: 1}}
					cf.OpenAI.Models = map[string]config.Alias{"gpt": {Provider: "up", Model: "gpt"}}
				})
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if c.leaves {
					time.AfterFunc(300*time.Millisecond, cancel)
				}
				req, _ := http.NewRequestWithContext(ctx, "POST", e.ts.URL+"/openai/v1/chat/completions",
					strings.NewReader(`{"model":"gpt","messages":[{"role":"user","content":"`+where+" "+c.what+`"}]}`))
				req.Header.Set("Authorization", "Bearer "+e.key("app", "client", nil, 0))
				res, err := http.DefaultClient.Do(req)
				if err == nil {
					res.Body.Close()
				}
				if !c.leaves && (err != nil || res.StatusCode != c.status) {
					t.Errorf("the caller got %v %v, want %d", res, err, c.status)
				}
				if st := e.auditStatus("gpt"); st != c.status {
					t.Errorf("audit status %d, want %d", st, c.status)
				}
			})
		}
	}
}

// A pause between two events that is longer than the limit of one write does not end the stream, over HTTP/2 either,
// where the server resets a stream as soon as its write deadline passes.
func TestStreamPauseLongerThanWriteLimit(t *testing.T) {
	old := sseWriteTimeout
	sseWriteTimeout = 100 * time.Millisecond
	t.Cleanup(func() { sseWriteTimeout = old })
	const pause = 300 * time.Millisecond
	e := providerEnv(t, streamProvider(t, []string{aiChunk + "\n\n", "data: [DONE]\n\n"}, pause, "close"), false)
	e.node("mac", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("llm")}, Features: streaming, ChatChunkDelay: pause})
	key := e.key("app", "client", nil, 0)
	for _, h2 := range []bool{false, true} {
		ts := httptest.NewUnstartedServer(e.srv.Handler())
		ts.EnableHTTP2 = h2
		ts.StartTLS()
		defer ts.Close()
		for _, c := range [][3]string{
			{"/openai/v1/chat/completions", `{"model":"llm","stream":true,"messages":[{"role":"user","content":"a"}]}`, "[DONE]"},
			{"/anthropic/v1/messages", `{"model":"llm","stream":true,"max_tokens":9,"messages":[{"role":"user","content":"a"}]}`, "message_stop"},
			{"/openai/v1/responses", `{"model":"llm","stream":true,"input":"a"}`, "response.completed"},
			{"/openai/v1/chat/completions", `{"model":"gpt-4o-mini","stream":true,"messages":[{"role":"user","content":"a"}]}`, "[DONE]"},
		} {
			req, _ := http.NewRequest("POST", ts.URL+c[0], strings.NewReader(c[1]))
			req.Header.Set("Authorization", "Bearer "+key)
			res, err := ts.Client().Do(req)
			if err != nil {
				t.Errorf("h2=%v %s: %v", h2, c[0], err)
				continue
			}
			b, err := io.ReadAll(res.Body)
			res.Body.Close()
			if err != nil || !strings.Contains(string(b), c[2]) || (res.ProtoMajor == 2) != h2 {
				t.Errorf("%s %s: %v: %q", res.Proto, c[0], err, b)
			}
		}
	}
}

// A stream that failed after its 200 is an error in the audit log and the metrics: a lost node, and a client that left.
func TestFailedStreamIsCountedAsError(t *testing.T) {
	e := providerEnv(t, streamProvider(t, []string{aiChunk + "\n\n"}, 0, "hang"), false)
	e.node("flaky", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("lost")}, Features: streaming, ChatDropAfter: 2})
	e.node("slow", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("slow")}, Features: streaming, ChatChunkDelay: 50 * time.Millisecond})
	key := e.key("app", "client", nil, 0)
	body := func(model string) string {
		return `{"model":"` + model + `","stream":true,"messages":[{"role":"user","content":"` + strings.Repeat("word ", 100) + `"}]}`
	}
	if r := e.do("POST", "/openai/v1/chat/completions", key, []byte(body("lost"))); r.status != 200 {
		t.Fatalf("%d %s", r.status, r.body)
	}
	if st := e.auditStatus("lost"); st != 502 {
		t.Errorf("node lost: audit status %d, want 502", st)
	}
	for _, model := range []string{"slow", "gpt-4o-mini"} {
		ctx, cancel := context.WithCancel(context.Background())
		req, _ := http.NewRequestWithContext(ctx, "POST", e.ts.URL+"/openai/v1/chat/completions", strings.NewReader(body(model)))
		req.Header.Set("Authorization", "Bearer "+key)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = res.Body.Read(make([]byte, 10)) // it has begun
		cancel()
		res.Body.Close()
		if st := e.auditStatus(model); st != 499 {
			t.Errorf("client of %s left: audit status %d, want 499", model, st)
		}
	}
	m := string(e.do("GET", "/metrics", adminKey, nil).body)
	for _, l := range strings.Split(m, "\n") {
		if strings.Contains(l, `"lost"`) && strings.Contains(l, `status="200"`) || strings.Contains(l, `duration`) && strings.Contains(l, `"lost"`) {
			t.Errorf("the failed stream counts as a success: %s", l)
		}
	}
}

// The listener's write limit does not cut an embeddings batch that runs longer than it while each run is in time.
func TestEmbeddingsBatchOutlastsWriteLimit(t *testing.T) {
	e := newEnv(t, nil)
	e.node("mac", fakenode.Options{Models: textModel(), Latency: 100 * time.Millisecond})
	ts := httptest.NewUnstartedServer(e.srv.Handler())
	ts.Config.WriteTimeout = 200 * time.Millisecond
	ts.Start()
	defer ts.Close()
	in := make([]string, 16)
	for i := range in {
		in[i] = fmt.Sprint("text ", i)
	}
	b, _ := json.Marshal(map[string]any{"model": "stub-text", "input": in})
	req, _ := http.NewRequest("POST", ts.URL+"/openai/v1/embeddings", strings.NewReader(string(b)))
	req.Header.Set("Authorization", "Bearer "+e.key("sdk", "client", nil, 0))
	t0 := time.Now()
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("after %v: %v", time.Since(t0), err)
	}
	defer res.Body.Close()
	if b, err := io.ReadAll(res.Body); res.StatusCode != 200 || err != nil || time.Since(t0) < ts.Config.WriteTimeout {
		t.Fatalf("after %v: %d %v %s", time.Since(t0), res.StatusCode, err, b)
	}
}
