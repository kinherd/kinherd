// SPDX-License-Identifier: Apache-2.0

package hub_test

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/guest"
	"kinherd.dev/hub/node-linux/internal/hub"
	"kinherd.dev/hub/node-linux/internal/llm"
	"kinherd.dev/hub/node-linux/internal/node"
	"kinherd.dev/hub/node-linux/internal/sealing"
)

// The texts that only the client and the model server may see.
const question, reply = "QUESTION-MARKER-7c1e", "ANSWER-MARKER-59d3"

// engine is a stub llama-server.
type engine struct {
	*httptest.Server
	mu     sync.Mutex
	bodies []string
	began  chan struct{} // one entry for each request with "wait" in it
	ended  chan struct{} // its client went away
	finish func()        // answers the waiting requests
}

func newEngine(t *testing.T) *engine {
	finish := make(chan struct{})
	e := &engine{began: make(chan struct{}, 9), ended: make(chan struct{}, 9), finish: sync.OnceFunc(func() { close(finish) })}
	e.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"status":"ok"}`)
			return
		}
		b, _ := io.ReadAll(r.Body)
		e.mu.Lock()
		e.bodies = append(e.bodies, string(b))
		e.mu.Unlock()
		switch {
		case bytes.Contains(b, []byte("wait")):
			e.began <- struct{}{}
			select {
			case <-r.Context().Done():
				e.ended <- struct{}{}
				return
			case <-finish:
			}
		case bytes.Contains(b, []byte("too long")):
			w.WriteHeader(400)
			_, _ = io.WriteString(w, `{"error":{"message":"does not fit: `+question+`"}}`)
			return
		case bytes.Contains(b, []byte("breaks")):
			w.WriteHeader(500)
			_, _ = io.WriteString(w, `{"error":{"message":"Failed to parse input at pos 3: `+reply+`"}}`)
			return
		case bytes.Contains(b, []byte("13 MB")):
			writeLong(w, "a", 13<<20)
			return
		case bytes.Contains(b, []byte("escapes")): // each is six bytes in the node's frame
			writeLong(w, "<", 4<<20)
			return
		}
		_, _ = io.WriteString(w, `{"id":"c1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"`+reply+
			`"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2},"timings":{"prompt_n":80,"predicted_n":20}}`)
	}))
	t.Cleanup(func() { e.finish(); e.Close() })
	return e
}

func writeLong(w io.Writer, char string, n int) {
	_, _ = io.WriteString(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"`+strings.Repeat(char, n)+
		`"}}],"usage":{"prompt_tokens":5,"completion_tokens":1}}`)
}

func (e *engine) seen() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.bodies)
}

// logBuf is a log that several goroutines write.
type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) Write(p []byte) (int, error) { l.mu.Lock(); defer l.mu.Unlock(); return l.b.Write(p) }
func (l *logBuf) String() string              { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

// rig is a whole node (link, sealing keys, chat model) with a stub model server and the test as its hub.
type rig struct {
	t     *testing.T
	n     *node.Node
	e     *engine
	c     *websocket.Conn
	pub   []byte // the node's job key
	hello map[string]any
	log   *logBuf
	paths config.Paths
	stop  context.CancelFunc
	ended chan error
	clear strings.Builder // the result frames as the hub sees them
	id    int
}

func newRig(t *testing.T) *rig {
	t.Setenv("AIGW_MDNS", "off")
	t.Setenv("AIGW_SEALING", "")
	conns := make(chan *websocket.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/connect") {
			http.NotFound(w, r)
			return
		}
		if c, err := websocket.Accept(w, r, nil); err == nil {
			c.SetReadLimit(16 << 20) // as the hub
			conns <- c
			<-r.Context().Done()
		}
	}))
	t.Cleanup(srv.Close)
	g := &rig{t: t, e: newEngine(t), log: &logBuf{}, ended: make(chan error, 1),
		paths: config.Paths{Config: t.TempDir(), Data: t.TempDir(), State: t.TempDir()}}
	s := config.Defaults()
	s.Policy = guest.Policy{MaxOtherCPUPercent: 1e6, CheckSeconds: 3600} // serves until the test says otherwise
	s.LLM = []llm.Config{{ID: "llm", URL: g.e.URL, Vision: true, Parallel: 2}, {ID: "off", URL: "http://127.0.0.1:1"}}
	creds := &config.Credentials{Token: "sk-node", WSURL: "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/nodes/connect"}
	creds.Pin.Link = hub.Origin(creds.WSURL)
	n, err := node.New(g.paths, s, creds, slog.New(slog.NewTextHandler(g.log, &slog.HandlerOptions{Level: slog.LevelDebug})), "test")
	if err != nil {
		t.Fatal(err)
	}
	g.n = n
	ctx, cancel := context.WithCancel(context.Background())
	g.stop = cancel
	done, hurry := make(chan struct{}), make(chan struct{})
	n.Hurry = hurry
	go func() { defer close(done); g.ended <- n.Serve(ctx) }()
	t.Cleanup(func() { close(hurry); cancel(); <-done })

	g.c = <-conns
	g.hello = g.read("hello")
	raw, _ := json.Marshal(g.hello["jobKey"])
	var jk sealing.JobKey
	if json.Unmarshal(raw, &jk) != nil || jk.Validate(time.Now()) != nil {
		t.Fatalf("hello jobKey %s", raw)
	}
	g.pub, _ = jk.PublicKey()
	g.write(map[string]any{"type": "welcome", "hub": "test-hub", "heartbeatSec": 30, "node": "box-1", "sealingNonce": "bm9uY2U="})
	for range 1000 {
		if st := n.Status(); st.Link.NodeName == "box-1" && st.LLM[0].State == llm.StateLoaded {
			return g
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the node is not ready: %+v", n.Status())
	return nil
}

func (g *rig) write(v any) {
	g.t.Helper()
	b, _ := json.Marshal(v)
	if err := g.c.Write(context.Background(), websocket.MessageText, b); err != nil {
		g.t.Fatal(err)
	}
}

// read returns the next frame of type typ; a sealed chat never sends chunks.
func (g *rig) read(typ string) map[string]any {
	g.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		_, b, err := g.c.Read(ctx)
		if err != nil {
			g.t.Fatalf("no %s from the node: %v", typ, err)
		}
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		if m["type"] == "chunk" {
			g.t.Fatalf("a chunk: %s", b)
		}
		if m["type"] == typ {
			g.clear.Write(b)
			return m
		}
	}
}

// send starts a run of model with the given body.
func (g *rig) send(model, contentType string, body []byte, other bool) {
	g.t.Helper()
	g.id++
	g.write(map[string]any{"type": "run", "id": fmt.Sprint("r", g.id), "model": model, "contentType": contentType,
		"bodyB64": base64.StdEncoding.EncodeToString(body), "otherOwner": other})
}

func (g *rig) seal(pub []byte, b sealing.Binding, body string, at time.Time) ([]byte, *sealing.Pending) {
	g.t.Helper()
	env, p, err := sealing.SealRequest(pub, b, "application/json", []byte(body), at)
	if err != nil {
		g.t.Fatal(err)
	}
	return env, p
}

// both runs body plain and sealed, demands the same status, usage, retry time and answer, and returns the answer.
func (g *rig) both(model, body string, other bool) (float64, string) {
	g.t.Helper()
	before := len(g.e.seen())
	g.send(model, "application/json", []byte(body), other)
	plain := g.read("result")
	plainSeen := g.e.seen()[before:]
	g.clear.Reset() // the plain answer is readable, of course

	env, p := g.seal(g.pub, sealing.Binding{Node: "box-1", Model: model}, body, time.Now())
	g.send(model, sealing.ContentType, env, other)
	sealed := g.read("result")
	b := sealed["body"].(map[string]any)
	renv, _ := base64.StdEncoding.DecodeString(fmt.Sprint(b["sealed"]))
	ct, inner, err := p.OpenResponse(renv)
	if err != nil || ct != "application/json" {
		g.t.Fatalf("the sealed answer does not open: %v %v", err, sealed)
	}
	for _, k := range []string{"status", "usage", "retryAfter"} {
		if fmt.Sprint(plain[k]) != fmt.Sprint(sealed[k]) {
			g.t.Errorf("%s: plain %v, sealed %v", k, plain[k], sealed[k])
		}
	}
	var in map[string]any
	_ = json.Unmarshal(inner, &in)
	if a, b := fmt.Sprint(plain["body"]), fmt.Sprint(in); a != b {
		g.t.Errorf("plain answer %s\nsealed answer %s", a, b)
	}
	if s := g.e.seen()[before+len(plainSeen):]; !slices.Equal(s, plainSeen) {
		g.t.Errorf("the model server saw %q for the plain run and %q for the sealed one", plainSeen, s)
	}
	if e, ok := in["error"].(map[string]any); ok { // after opening: the code stays readable, the text does not
		if out := b["error"].(map[string]any); out["code"] != e["code"] || out["message"] != "sealed" {
			g.t.Errorf("readable error %v for %v", out, e)
		}
	}
	return sealed["status"].(float64), string(inner)
}

func chat(text string) string {
	return `{"messages":[{"role":"user","content":"` + question + ` ` + text + `"}],"max_tokens":9,"stream":true}`
}

// A sealed chat gets the answer, the token counts and the errors of a plain one, and the model server the same request.
// No log line, no file of the node and nothing outside the ciphertext holds a word of question or answer.
func TestSealedChat(t *testing.T) {
	g := newRig(t)
	if f := fmt.Sprint(g.hello["features"]); !strings.Contains(f, hub.FeatureSealedChat) {
		t.Errorf("features %s", f)
	}
	if st, a := g.both("llm", chat("hello"), false); st != 200 || !strings.Contains(a, reply) {
		t.Errorf("%v %s", st, a)
	}
	if st, a := g.both("llm", chat("too long"), false); st != 400 || !strings.Contains(a, question) {
		t.Errorf("an error of the model server: %v %s", st, a)
	}
	if st, a := g.both("llm", chat("breaks"), false); st != 500 || strings.Contains(a, "MARKER") {
		t.Errorf("a failure of the model server: %v %s", st, a)
	}
	if st, _ := g.both("llm", `{"prompt":"`+question+`"}`, false); st != 400 {
		t.Errorf("no messages: %v", st)
	}
	if st, _ := g.both("llm", "", false); st != 411 {
		t.Errorf("empty: %v", st)
	}
	if n := len(g.e.seen()); n != 6 || strings.Contains(g.e.seen()[1], "stream") {
		t.Errorf("model server requests: %q", g.e.seen())
	}
	g.stop()
	if err := <-g.ended; err != nil {
		t.Error(err)
	}
	places := map[string]string{"log": g.log.String(), "frames": g.clear.String()}
	for _, d := range []string{g.paths.Config, g.paths.Data, g.paths.State} {
		_ = filepath.WalkDir(d, func(p string, e os.DirEntry, err error) error {
			if err == nil && !e.IsDir() {
				b, _ := os.ReadFile(p)
				places[p] = string(b)
			}
			return err
		})
	}
	if !strings.Contains(places["log"], "chat answered") || !strings.Contains(places["log"], "model server error") || !strings.Contains(places[filepath.Join(g.paths.State, "status.json")], `"served"`) {
		t.Error("the log or status.json does not tell of the runs: the search below proves nothing")
	}
	for name, s := range places {
		if strings.Contains(s, "MARKER") {
			t.Errorf("%s holds the text of a chat: %s", name, s)
		}
	}
}

// What refuses a sealed picture or a plain chat refuses a sealed chat, and the model server hears nothing of it.
func TestSealedChatRefused(t *testing.T) {
	g := newRig(t)
	mine := sealing.Binding{Node: "box-1", Model: "llm"}
	other, _ := ecdh.X25519().GenerateKey(nil)
	now := time.Now()
	for _, c := range []struct {
		name   string
		pub    []byte
		b      sealing.Binding
		at     time.Time
		status float64
		code   string
	}{
		{"another key", other.PublicKey().Bytes(), mine, now, 409, "job_key_unknown"},
		{"another model", g.pub, sealing.Binding{Node: "box-1", Model: "off"}, now, 400, "sealed_invalid"},
		{"another node", g.pub, sealing.Binding{Node: "box-2", Model: "llm"}, now, 400, "sealed_invalid"},
		{"too old", g.pub, mine, now.Add(-time.Hour), 400, "sealed_stale"},
	} {
		env, _ := g.seal(c.pub, c.b, chat(""), c.at)
		g.send("llm", sealing.ContentType, env, false)
		r := g.read("result")
		b := r["body"].(map[string]any)
		if r["status"] != c.status || b["error"].(map[string]any)["code"] != c.code || b["sealed"] != nil {
			t.Errorf("%s: %v", c.name, r)
		}
	}
	if n := len(g.e.seen()); n != 0 {
		t.Fatalf("%d refused requests reached the model server", n)
	}
	env, _ := g.seal(g.pub, mine, chat(""), now)
	g.send("llm", sealing.ContentType, env, false)
	g.read("result")
	g.send("llm", sealing.ContentType, env, false)
	if r := g.read("result"); r["status"] != 409.0 || r["body"].(map[string]any)["error"].(map[string]any)["code"] != "sealed_replay" {
		t.Errorf("replay: %v", r)
	}

	refused := func(what, model, body string, other bool, want float64) {
		t.Helper()
		if st, a := g.both(model, body, other); st != want {
			t.Errorf("%s: %v %s", what, st, a)
		}
	}
	refused("a model that is not loaded", "off", chat(""), false, 503)
	g.write(map[string]any{"type": "revocations", "list": nil}) // the hub publishes lists and this node has none yet
	for range 500 {
		if r := g.n.Status().Revocations; r != nil && r.OtherOwners == "refused" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	refused("another owner", "llm", chat(""), true, 503)
	g.n.SetDecision(guest.Decision{Reason: "user active"})
	refused("paused", "llm", chat(""), false, 503)
	if n := len(g.e.seen()); n != 1 {
		t.Fatalf("the model server got %d requests, want the one that was not refused", n)
	}
}

// The hub cannot look into a sealed chat, so the node holds the rules that the hub holds for a plain one.
func TestSealedChatContent(t *testing.T) {
	g := newRig(t)
	run := func(body string) (float64, string) {
		t.Helper()
		env, p := g.seal(g.pub, sealing.Binding{Node: "box-1", Model: "llm"}, body, time.Now())
		g.send("llm", sealing.ContentType, env, false)
		r := g.read("result")
		renv, _ := base64.StdEncoding.DecodeString(r["body"].(map[string]any)["sealed"].(string))
		_, inner, err := p.OpenResponse(renv)
		if err != nil {
			t.Fatal(err)
		}
		return r["status"].(float64), string(inner)
	}
	parts := func(p string) string { return `{"messages":[{"role":"user","content":[` + p + `]}]}` }
	const inline = `{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}`
	for _, body := range []string{
		parts(`{"type":"image_url","image_url":{"url":"http://192.0.2.1/a.png"}}`),
		parts(`{"type":"image_url","image_url":"file:///etc/hosts"}`),
		parts(`{"type":"image_url","image_url":{"url":"http://192.0.2.1/a.png","URL":"data:image/png;base64,AAAA"}}`),
		parts(`{"type":"image_url","image_url":{"url":"http://192.0.2.1/a.png"},"IMAGE_URL":"data:image/png;base64,AAAA"}`),
		parts(`{"type":"video_url","video_url":{"url":"http://192.0.2.1/a.mp4"}}`),
		parts(strings.Repeat(inline+",", 16) + inline),
		`{"messages":[{"role":"user","content":{"type":"image_url"}}]}`,
		`{"messages":"hi"}`,
		`{"n":2,"messages":[{"role":"user","content":"hi"}]}`,
	} {
		if st, a := run(body); st != 400 || !strings.Contains(a, "bad_request") {
			t.Errorf("%.120s: %v %s", body, st, a)
		}
	}
	if n := len(g.e.seen()); n != 0 {
		t.Fatalf("%d refused requests reached the model server", n)
	}
	for _, body := range []string{parts(`{"type":"text","text":"what is this"},` + inline),
		`{"n":1,"messages":[{"role":"assistant","content":null,"tool_calls":[]},{"role":"user","content":"hi"}]}`} {
		if st, a := run(body); st != 200 {
			t.Errorf("%s: %v %s", body, st, a)
		}
	}
}

// A cancel ends the work of the model server; a node that is told to stop lets a sealed chat finish.
func TestSealedChatCancelAndStop(t *testing.T) {
	g := newRig(t)
	mine := sealing.Binding{Node: "box-1", Model: "llm"}
	env, _ := g.seal(g.pub, mine, chat("wait"), time.Now())
	g.send("llm", sealing.ContentType, env, false)
	<-g.e.began
	g.write(map[string]any{"type": "cancel", "id": fmt.Sprint("r", g.id)})
	select {
	case <-g.e.ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the model server goes on after a cancel")
	}
	if r := g.read("result"); r["status"] != 504.0 || r["body"].(map[string]any)["sealed"] == nil {
		t.Errorf("cancelled: %v", r)
	}

	env, p := g.seal(g.pub, mine, chat("wait"), time.Now())
	g.send("llm", sealing.ContentType, env, false)
	<-g.e.began
	g.stop()
	time.Sleep(200 * time.Millisecond)
	g.e.finish()
	r := g.read("result")
	renv, _ := base64.StdEncoding.DecodeString(fmt.Sprint(r["body"].(map[string]any)["sealed"]))
	if _, inner, err := p.OpenResponse(renv); r["status"] != 200.0 || err != nil || !strings.Contains(string(inner), reply) {
		t.Errorf("a stopping node: %v %v", r, err)
	}
	if err := <-g.ended; err != nil {
		t.Error(err)
	}
}

// The hub ends the link on a frame over 16 MiB, and with it every other run on the node. An answer that does not fit,
// sealed (a third larger) or escaped, is an error of its own run only.
func TestAnswerOverFrameLimit(t *testing.T) {
	g := newRig(t)
	g.send("llm", "application/json", []byte(chat("wait")), false)
	<-g.e.began

	env, p := g.seal(g.pub, sealing.Binding{Node: "box-1", Model: "llm"}, chat("13 MB"), time.Now())
	g.send("llm", sealing.ContentType, env, false)
	r := g.read("result")
	b := r["body"].(map[string]any)
	renv, _ := base64.StdEncoding.DecodeString(fmt.Sprint(b["sealed"]))
	_, inner, err := p.OpenResponse(renv)
	if r["status"] != 502.0 || err != nil || !strings.Contains(string(inner), "too large") || fmt.Sprint(b["error"]) != "map[code:internal message:sealed]" {
		t.Errorf("sealed: %v %.200s %v", r["status"], inner, err)
	}
	if u := fmt.Sprint(r["usage"]); u != "map[input_tokens:5 output_tokens:1]" {
		t.Errorf("sealed: usage %s", u)
	}

	g.send("llm", "application/json", []byte(chat("13 MB")), false)
	if r := g.read("result"); r["status"] != 200.0 {
		t.Errorf("plain, fits: %v", r["status"])
	}
	g.send("llm", "application/json", []byte(chat("escapes")), false)
	if r := g.read("result"); r["status"] != 502.0 || !strings.Contains(fmt.Sprint(r["body"]), "too large") || r["usage"] == nil {
		t.Errorf("plain, does not fit: %v %.200v", r["status"], r["body"])
	}

	g.e.finish()
	if r := g.read("result"); r["id"] != "r1" || r["status"] != 200.0 {
		t.Errorf("the run beside them: %v %v", r["id"], r["status"])
	}
}
