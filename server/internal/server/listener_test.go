// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
)

// listener serves e's hub with the limits of the command's own listener (cmd/server, config.Timeouts), which
// httptest.NewServer does not set, over TLS when h2 (the hub speaks HTTP/2 only there).
func (e *env) listener(h2 bool) *httptest.Server {
	e.t.Helper()
	ts := httptest.NewUnstartedServer(e.srv.Handler())
	t := e.cfg.Timeouts
	ts.Config.ReadHeaderTimeout = time.Duration(t.ReadHeaderSec) * time.Second
	ts.Config.ReadTimeout = time.Duration(t.ReadSec) * time.Second
	ts.Config.WriteTimeout = time.Duration(t.WriteSec) * time.Second
	ts.Config.IdleTimeout = time.Duration(t.IdleSec) * time.Second
	ts.Config.MaxHeaderBytes = 64 << 10
	if h2 {
		ts.EnableHTTP2 = true
		ts.StartTLS()
	} else {
		ts.Start()
	}
	e.t.Cleanup(ts.Close)
	return ts
}

// set changes a limit for one test.
func set(t *testing.T, limit *time.Duration, d time.Duration) {
	old := *limit
	*limit = d
	t.Cleanup(func() { *limit = old })
}

// post sends a request and reads the whole answer; headers is when its headers came.
func post(ts *httptest.Server, path, key, body string) (res *http.Response, answer string, headers time.Duration, err error) {
	req, _ := http.NewRequest("POST", ts.URL+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	t0 := time.Now()
	if res, err = ts.Client().Do(req); err != nil {
		return nil, "", 0, err
	}
	defer res.Body.Close()
	headers = time.Since(t0)
	b, err := io.ReadAll(res.Body)
	return res, string(b), headers, err
}

// streamAPIs are the three APIs that stream a chat of a node: path, body for model %q, and the last event.
var streamAPIs = [][3]string{
	{"/openai/v1/chat/completions", `{"model":%q,"stream":true,"messages":[{"role":"user","content":"a b"}]}`, "[DONE]"},
	{"/anthropic/v1/messages", `{"model":%q,"stream":true,"max_tokens":9,"messages":[{"role":"user","content":"a b"}]}`, "message_stop"},
	{"/openai/v1/responses", `{"model":%q,"stream":true,"input":"a b"}`, "response.completed"},
}

const comment = ": keep-alive\n\n"

// Behind the real listener, with a write limit of 1 s: a node that is silent for longer than that keeps the stream alive
// with comment lines, before its first token and between two, and the whole answer follows, streamed or in one piece.
func TestListenerSilentNode(t *testing.T) {
	set(t, &sseKeepAlive, 200*time.Millisecond)
	set(t, &sseWriteTimeout, 100*time.Millisecond) // shorter than the silence between two writes, as in real life
	const silent = 1200 * time.Millisecond
	e := newEnv(t, func(c *config.Config) { c.Timeouts.WriteSec, c.Nodes.MaxInFlight = 1, 10 })
	wait := func(protocol.Run) { time.Sleep(silent) }
	model := func(id string) []protocol.Model { return []protocol.Model{fakenode.ChatModel(id)} }
	e.node("streams", fakenode.Options{Models: model("first"), Features: streaming, Seen: wait})
	e.node("pauses", fakenode.Options{Models: model("pause"), Features: streaming, ChatChunkDelay: silent / 2})
	e.node("whole", fakenode.Options{Models: model("whole"), Seen: wait})
	e.node("quick", fakenode.Options{Models: model("quick"), Features: streaming})
	key := e.key("app", "client", nil, 0)
	check := func(ts *httptest.Server, h2 bool, api [3]string, m string) {
		what := fmt.Sprintf("h2 %v, %s, %s", h2, api[0], m)
		res, body, headers, err := post(ts, api[0], key, fmt.Sprintf(api[1], m))
		if err != nil || res.StatusCode != 200 || (res.ProtoMajor == 2) != h2 || !strings.Contains(body, "echo:") || !strings.Contains(body, api[2]) {
			t.Errorf("%s: %v %q", what, err, body)
			return
		}
		early, n, wrong := strings.HasPrefix(body, comment), strings.Count(body, comment), false
		switch m {
		case "first", "whole": // the headers came long before the node answered
			wrong = !early || n < 2 || headers > silent/2
		case "pause":
			wrong = early || n == 0
		case "quick":
			wrong = n != 0
		}
		if path := res.Header.Get(HeaderPathDetail); wrong || (path == "") != early {
			t.Errorf("%s: headers after %v, path %q, %d comments: %q", what, headers, path, n, body)
		}
	}
	var wg sync.WaitGroup
	for _, h2 := range []bool{false, true} {
		ts := e.listener(h2)
		for _, api := range streamAPIs {
			for _, m := range []string{"first", "pause", "whole", "quick"} {
				wg.Add(1)
				go func() { defer wg.Done(); check(ts, h2, api, m) }()
			}
		}
	}
	wg.Wait()
}

// A node that fails after a keep-alive ends the stream with an error event of the API; the audit log has the status.
func TestFailureAfterKeepAlive(t *testing.T) {
	set(t, &sseKeepAlive, 50*time.Millisecond)
	e := newEnv(t, nil)
	e.node("mac", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("llm")}, Features: streaming, Handle: func(*websocket.Conn, protocol.Run) (protocol.Result, bool) {
		time.Sleep(200 * time.Millisecond)
		return protocol.Result{Status: 500, Body: json.RawMessage(`{"error":{"code":"internal","message":"out of memory"}}`)}, true
	}})
	key := e.key("app", "client", nil, 0)
	for i, api := range streamAPIs {
		r := e.do("POST", api[0], key, []byte(fmt.Sprintf(api[1], "llm")))
		if b := string(r.body); r.status != 200 || !strings.HasPrefix(b, comment) || !strings.Contains(b, "out of memory") || strings.Contains(b, api[2]) {
			t.Errorf("%s: %d %q", api[0], r.status, b)
		}
		waitFor(t, "the audit entry", func() bool {
			es, _, err := e.st.AuditPage(10, 0, "", "llm")
			return err == nil && len(es) == i+1 && es[0].Status == 500
		})
	}
}

// A null among the tool calls of an answer in one piece does not end the stream, before a keep-alive or after one.
func TestStreamOfNullToolCall(t *testing.T) {
	set(t, &sseKeepAlive, 50*time.Millisecond)
	e := newEnv(t, nil)
	for model, silent := range map[string]time.Duration{"quick": 0, "slow": 200 * time.Millisecond} {
		e.node(model, fakenode.Options{Models: []protocol.Model{fakenode.ChatModel(model)}, Handle: func(*websocket.Conn, protocol.Run) (protocol.Result, bool) {
			time.Sleep(silent)
			return protocol.Result{Status: 200, Body: json.RawMessage(`{"choices":[{"index":0,"finish_reason":"tool_calls",
				"message":{"role":"assistant","content":null,"tool_calls":[null,{"id":"call_1","type":"function","function":{"name":"find","arguments":"{}"}}]}}]}`)}, true
		}})
	}
	key := e.key("app", "client", nil, 0)
	for _, model := range []string{"quick", "slow"} {
		for _, api := range streamAPIs {
			r := e.do("POST", api[0], key, []byte(fmt.Sprintf(api[1], model)))
			if b := string(r.body); r.status != 200 || !strings.Contains(b, `"find"`) || !strings.Contains(b, api[2]) || strings.HasPrefix(b, comment) != (model == "slow") {
				t.Errorf("%s, %s: %d %q", api[0], model, r.status, b)
			}
		}
	}
}

// A handler that panics is an error in the audit log, also after its answer has begun with 200.
func TestPanicIsRecordedAsError(t *testing.T) {
	e := newEnv(t, nil)
	for model, begun := range map[string]bool{"before": false, "after": true} {
		w := httptest.NewRecorder()
		e.srv.wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			info(r).model = model
			if begun {
				_, _ = w.Write([]byte(comment))
			}
			panic("test")
		})).ServeHTTP(w, httptest.NewRequest("POST", "/openai/v1/chat/completions", nil))
		if want := map[bool]int{false: 500, true: 200}[begun]; w.Code != want {
			t.Errorf("%s: answered %d, want %d", model, w.Code, want)
		}
		if st := e.auditStatus(model); st != 500 {
			t.Errorf("%s: audit status %d, want 500", model, st)
		}
	}
}

// panicAt panics at the nth Write.
type panicAt struct {
	*httptest.ResponseRecorder
	n int
}

func (w *panicAt) Write(b []byte) (int, error) {
	if w.n--; w.n == 0 {
		panic("test")
	}
	return w.ResponseRecorder.Write(b)
}

// A stream that a panic ends says so in the API's own error event, and the node takes requests again: one that answers
// in one piece and one that streams.
func TestPanicEndsTheStreamWithAnError(t *testing.T) {
	t.Run("one piece", func(t *testing.T) { testPanicEndsTheStream(t, nil) })
	t.Run("streaming", func(t *testing.T) { testPanicEndsTheStream(t, streaming) })
}

func testPanicEndsTheStream(t *testing.T, features []string) {
	e := newEnv(t, nil)
	e.node("mac", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("llm")}, Features: features})
	key := e.key("app", "client", nil, 0)
	for path, c := range map[string]struct{ body, want string }{
		"/openai/v1/chat/completions": {`{"model":"llm","stream":true,"messages":[{"role":"user","content":"one two three"}]}`, `data: {"error":{`},
		"/openai/v1/responses":        {`{"model":"llm","stream":true,"input":"one two three"}`, "event: response.failed\n"},
		"/anthropic/v1/messages":      {`{"model":"llm","stream":true,"max_tokens":50,"messages":[{"role":"user","content":"one two three"}]}`, "event: error\n"},
	} {
		w := &panicAt{httptest.NewRecorder(), 2}
		r := httptest.NewRequest("POST", path, strings.NewReader(c.body))
		r.Header.Set("Authorization", "Bearer "+key)
		r.Header.Set("Content-Type", "application/json")
		e.srv.Handler().ServeHTTP(w, r)
		events := strings.Split(strings.TrimSpace(w.Body.String()), "\n\n")
		if last := events[len(events)-1]; w.Code != 200 || len(events) != 2 || !strings.HasPrefix(last, c.want) || !strings.Contains(last, "internal error") {
			t.Errorf("%s: %d %q", path, w.Code, events)
		}
		if n := e.srv.nodes.Snapshot()[0].InFlight; n != 0 {
			t.Errorf("%s: %d requests still count as running on the node", path, n)
		}
	}
}

// A stream that began with a keep-alive and is then cut names the node that had begun to answer in the audit log.
func TestStreamCutAfterKeepAliveNamesTheNode(t *testing.T) {
	set(t, &sseKeepAlive, 50*time.Millisecond)
	e := newEnv(t, nil)
	e.node("flaky", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("llm")}, Features: streaming, ChatDropAfter: 2,
		Seen: func(protocol.Run) { time.Sleep(200 * time.Millisecond) }})
	r := e.do("POST", streamAPIs[0][0], e.key("app", "client", nil, 0), []byte(fmt.Sprintf(streamAPIs[0][1], "llm")))
	if b := string(r.body); !strings.HasPrefix(b, comment) || !strings.Contains(b, "echo:") || !strings.Contains(b, "peer_unavailable") {
		t.Fatalf("%q", b)
	}
	e.auditStatus("llm")
	if es, _, _ := e.st.AuditPage(1, 0, "", "llm"); es[0].Node != "flaky" || es[0].Path == "" {
		t.Errorf("audit: %+v", es[0])
	}
}

// A client that stops reading is a client that left: the audit log says 499, for an answer a node gave in one piece and
// for a cloud provider's stream.
func TestClientThatStopsReading(t *testing.T) {
	set(t, &sseWriteTimeout, 200*time.Millisecond)
	long := strings.Repeat("word ", 200_000)
	event := `data: {"choices":[{"index":0,"delta":{"content":"` + long + `"}}]}` + "\n\n"
	e := providerEnv(t, streamProvider(t, slices.Repeat([]string{event}, 20), 0, "close"), false)
	e.node("mac", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("llm")}, Handle: func(*websocket.Conn, protocol.Run) (protocol.Result, bool) {
		b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "finish_reason": "stop",
			"message": map[string]any{"role": "assistant", "content": strings.Repeat(long, 7)}}}})
		return protocol.Result{Status: 200, Body: b}, true
	}})
	key := e.key("app", "client", nil, 0)
	for _, model := range []string{"llm", "gpt-4o-mini"} {
		c, err := net.Dial("tcp", e.ts.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.(*net.TCPConn).SetReadBuffer(4 << 10)
		body := fmt.Sprintf(streamAPIs[0][1], model)
		fmt.Fprintf(c, "POST %s HTTP/1.1\r\nHost: hub\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n%s", streamAPIs[0][0], key, len(body), body)
		if st := e.auditStatus(model); st != 499 {
			t.Errorf("%s: audit status %d, want 499", model, st)
		}
	}
}

// lostAt is a client that is gone when the event with last comes.
type lostAt struct {
	*httptest.ResponseRecorder
	last string
}

func (w lostAt) Write(b []byte) (int, error) {
	if strings.Contains(string(b), w.last) {
		return 0, net.ErrClosed
	}
	return w.ResponseRecorder.Write(b)
}

// The same holds for the events after the last token.
func TestClientGoneAtTheLastEvent(t *testing.T) {
	e := newEnv(t, nil)
	key := e.key("app", "client", nil, 0)
	for i, api := range streamAPIs {
		model := fmt.Sprintf("llm-%d", i)
		e.node(model, fakenode.Options{Models: []protocol.Model{fakenode.ChatModel(model)}, Features: streaming})
		r := httptest.NewRequest("POST", api[0], strings.NewReader(fmt.Sprintf(api[1], model)))
		r.Header.Set("Authorization", "Bearer "+key)
		w := lostAt{httptest.NewRecorder(), api[2]}
		e.srv.Handler().ServeHTTP(w, r)
		if st := e.auditStatus(model); st != 499 || !strings.Contains(w.Body.String(), "echo:") {
			t.Errorf("%s: audit status %d, want 499: %s", api[0], st, w.Body)
		}
	}
}

// An embeddings batch may run longer than the listener's write limit while each of its runs is in time.
func TestListenerLongEmbeddingsBatch(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.Timeouts.WriteSec, c.Nodes.MaxInFlight = 1, 10 })
	e.node("mac", fakenode.Options{Models: textModel(), Latency: 400 * time.Millisecond})
	key := e.key("app", "client", nil, 0)
	in, _ := json.Marshal(slices.Repeat([]string{"text"}, 4*embeddingsAtOnce))
	for _, h2 := range []bool{false, true} {
		ts := e.listener(h2)
		t0 := time.Now()
		res, body, _, err := post(ts, "/openai/v1/embeddings", key, `{"model":"stub-text","input":`+string(in)+`}`)
		if took := time.Since(t0); err != nil || res.StatusCode != 200 || (res.ProtoMajor == 2) != h2 || took < ts.Config.WriteTimeout {
			t.Errorf("h2 %v, after %v: %v %.200s", h2, took, err, body)
		}
	}
}
