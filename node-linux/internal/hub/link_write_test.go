// SPDX-License-Identifier: Apache-2.0

package hub

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// slowConn sends at most rate bytes a second.
type slowConn struct {
	net.Conn
	rate int
	free time.Time // when the bytes so far are out
	sent *atomic.Int64
}

func (c *slowConn) Write(b []byte) (int, error) {
	if now := time.Now(); c.free.Before(now) {
		c.free = now
	}
	c.free = c.free.Add(time.Duration(len(b)) * time.Second / time.Duration(c.rate))
	time.Sleep(time.Until(c.free))
	c.sent.Add(int64(len(b)))
	return c.Conn.Write(b)
}

// slowBackend answers the runs "large" and "large2" with 8 MB and holds the others until block is closed.
type slowBackend struct {
	*fakeBackend
	chunk chan struct{} // closed when the chat "story" has its chunk ready
}

func (b slowBackend) Run(_ context.Context, _, _ string, body []byte) (int, json.RawMessage, int) {
	if strings.HasPrefix(string(body), "large") {
		return 200, json.RawMessage(`"` + strings.Repeat("a", 8<<20) + `"`), 0
	}
	<-b.block
	return 200, json.RawMessage(`{}`), 0
}

func (b slowBackend) IsChat(model string) bool { return model == "story" }

// Chat streams one chunk and says so right before.
func (b slowBackend) Chat(_ context.Context, _ string, _ []byte, emit func(json.RawMessage) error) ChatAnswer {
	close(b.chunk)
	if err := emit(json.RawMessage(`"once upon a time"`)); err != nil {
		return ChatAnswer{Status: 499, Body: ErrorBody("canceled", "stopped")}
	}
	return ChatAnswer{Status: 200, Body: json.RawMessage(`{}`)}
}

// slowLink is a connected node that uploads rate bytes a second. The result of its run "large" is on its way.
func slowLink(t *testing.T, rate int, set func(*Link)) (h *fakeHub, c *websocket.Conn, finish func()) {
	h = newHub(t)
	be := slowBackend{&fakeBackend{block: make(chan struct{})}, make(chan struct{})}
	finish = sync.OnceFunc(func() { close(be.block) })
	l := &Link{URL: h.url(), Token: "t", Backend: be, MaxInFlight: 2}
	var sent atomic.Int64
	l.dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		_ = c.(*net.TCPConn).SetWriteBuffer(64 << 10) // what waits there counts as sent
		return &slowConn{Conn: c, rate: rate, sent: &sent}, nil
	}
	set(l)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); l.Run(ctx) }()
	t.Cleanup(func() { finish(); cancel(); <-done })
	c = <-h.conns
	c.SetReadLimit(MaxFrame)
	readJSON(t, c) // hello
	write(t, c, Welcome{Type: TypeWelcome, Hub: "h", Node: "n", HeartbeatSec: 300})
	startRun(t, c, "large")
	for end := time.Now().Add(20 * time.Second); sent.Load() < 64<<10; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the large result never started")
		}
	}
	return h, c, finish
}

func startRun(t *testing.T, c *websocket.Conn, id string) {
	write(t, c, map[string]any{"type": TypeRun, "id": id, "model": "m1", "contentType": "text/plain",
		"bodyB64": base64.StdEncoding.EncodeToString([]byte(id))})
}

// A large result on a slow link may take longer than the stall limit as long as it moves. Pings are answered both ways
// meanwhile, also when the node refuses a run, and the other runs on the node keep their link.
func TestPingDuringSlowResult(t *testing.T) {
	t.Parallel()
	_, c, finish := slowLink(t, 1<<20, func(l *Link) { l.PingEvery, l.writeStall = 3*time.Second, 4*time.Second })
	startRun(t, c, "beside")
	startRun(t, c, "third")
	startRun(t, c, "refused")

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	large := make(chan struct{})
	pings := make(chan error, 1)
	go func() {
		for {
			pctx, cancel := context.WithTimeout(ctx, 4*time.Second)
			err := c.Ping(pctx)
			cancel()
			select {
			case <-large:
				pings <- nil
				return
			case <-time.After(200 * time.Millisecond):
			}
			if err != nil {
				pings <- err
				return
			}
		}
	}()
	got := map[string]int{}
	for len(got) < 4 {
		_, b, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("after the results %v: %v", got, err)
		}
		var r struct {
			ID     string
			Status int
			Body   json.RawMessage
		}
		if json.Unmarshal(b, &r) != nil || r.ID == "" {
			continue
		}
		got[r.ID] = r.Status
		if r.ID == "large" {
			if len(r.Body) < 8<<20 {
				t.Errorf("the large result has %d bytes", len(r.Body))
			}
			close(large)
			finish()
		}
	}
	if s := fmt.Sprint(got); s != "map[beside:200 large:200 refused:429 third:200]" {
		t.Error(s)
	}
	if err := <-pings; err != nil {
		t.Errorf("the hub's ping: %v", err)
	}
}

// escapes answers with 4 MB of a character that takes six bytes in the node's frame: more than the hub reads.
type escapes struct{ *fakeBackend }

func (escapes) Run(context.Context, string, string, []byte) (int, json.RawMessage, int) {
	return 200, json.RawMessage(`"` + strings.Repeat("<", 4<<20) + `"`), 0
}

// The hub ends the link on a frame over 16 MiB, and with it every other run on the node. An answer that does not fit is an
// error of its own run only.
func TestResultOverFrameLimit(t *testing.T) {
	h := newHub(t)
	l := &Link{URL: h.url(), Token: "t", Backend: escapes{&fakeBackend{}}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); l.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	c := <-h.conns
	c.SetReadLimit(MaxFrame)
	readJSON(t, c) // hello
	write(t, c, Welcome{Type: TypeWelcome, Hub: "h", Node: "n", HeartbeatSec: 300})
	for _, id := range []string{"first", "second"} { // the link goes on
		startRun(t, c, id)
		r := readJSON(t, c)
		for r["type"] != TypeResult {
			r = readJSON(t, c)
		}
		if r["id"] != id || r["status"] != 502.0 || !strings.Contains(fmt.Sprint(r["body"]), "too large") {
			t.Errorf("%.200v", r)
		}
	}
}

// The large answer of a run the hub cancelled while it waited stays on the node: only a short result goes out, and the
// answers of other callers do not wait for its megabytes.
func TestCanceledLargeResult(t *testing.T) {
	t.Parallel()
	var l *Link
	_, c, finish := slowLink(t, 2<<20, func(x *Link) { l = x })
	startRun(t, c, "large2")
	for end := time.Now().Add(3 * time.Second); l.Status().Served < 2; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the second answer was not ready in time")
		}
	}
	write(t, c, Cancel{Type: TypeCancel, ID: json.RawMessage(`"large2"`)})
	startRun(t, c, "other")
	finish()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	got := map[string]string{}
	for len(got) < 3 {
		_, b, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("after the results %v: %v", got, err)
		}
		var r struct {
			ID     string
			Status int
			Body   json.RawMessage
		}
		if json.Unmarshal(b, &r) == nil && r.ID != "" {
			got[r.ID] = fmt.Sprint(r.Status, len(r.Body) > 1<<20)
		}
	}
	if s := fmt.Sprint(got); s != "map[large:200 true large2:499 false other:200 false]" {
		t.Error(s)
	}
}

// A chunk of a stream that the hub cancelled while the chunk waited behind a large result stays on the node too.
func TestCanceledChunk(t *testing.T) {
	t.Parallel()
	var l *Link
	_, c, _ := slowLink(t, 4<<20, func(x *Link) { l = x })
	write(t, c, map[string]any{"type": TypeRun, "id": "story", "model": "story", "contentType": "application/json", "bodyB64": "e30=", "stream": true})
	<-l.Backend.(slowBackend).chunk
	time.Sleep(50 * time.Millisecond) // the chunk waits now; the large result takes 2 s
	write(t, c, Cancel{Type: TypeCancel, ID: json.RawMessage(`"story"`)})
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	var got []string
	for len(got) < 2 {
		_, b, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("after %v: %v", got, err)
		}
		var f struct {
			Type, ID string
			Status   int
		}
		if json.Unmarshal(b, &f) == nil && f.ID != "" {
			got = append(got, fmt.Sprint(f.Type, " ", f.ID, " ", f.Status))
		}
	}
	if s := fmt.Sprint(got); s != "[result large 200 result story 499]" {
		t.Error(s)
	}
}

// A node on the public URL does not go back to the LAN while a result is still on its way: that would lose it.
func TestNoReturnToTheLANDuringAResult(t *testing.T) {
	t.Parallel()
	var l *Link
	_, c, _ := slowLink(t, 8<<20, func(x *Link) { l = x })
	l.mu.Lock()
	l.LAN = []Endpoint{{URL: "wss://127.0.0.1:1/v1/nodes/connect"}}
	l.mu.Unlock()
	if s := l.Status(); s.InFlight != 0 || s.Served != 1 {
		t.Fatalf("the job should be over and its result on its way: %+v", s)
	}
	if _, tried := l.lanBack(context.Background()); tried {
		t.Error("the node looks for the LAN while its result is on its way")
	}
	if r := readJSON(t, c); r["id"] != "large" {
		t.Fatalf("%v", r["id"])
	}
	for end := time.Now().Add(10 * time.Second); !l.Idle(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("still not idle")
		}
	}
	if _, tried := l.lanBack(context.Background()); !tried {
		t.Error("the node does not look for the LAN afterwards")
	}
}

// The large answers of runs the hub cancelled are released at the cancel, while another large result is still on its way
// (the hub reads nothing until they are). Not parallel: it measures the heap.
func TestCanceledResultsReleaseMemory(t *testing.T) {
	var l *Link
	_, c, _ := slowLink(t, 8<<20, func(x *Link) { l = x })
	heap := func() int {
		runtime.GC()
		runtime.GC() // the second one empties the pools
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return int(m.HeapAlloc >> 20)
	}
	before := heap()
	for i := range int64(4) { // 8 MB each; the hub wants only the first
		id := fmt.Sprint("large", i)
		startRun(t, c, id)
		for end := time.Now().Add(10 * time.Second); l.Status().Served < i+2; time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("the answer %s was not ready in time", id)
			}
		}
		if i > 0 {
			write(t, c, Cancel{Type: TypeCancel, ID: json.RawMessage(`"` + id + `"`)})
		}
	}
	got := heap()
	for end := time.Now().Add(3 * time.Second); got > before+12 && time.Now().Before(end); got = heap() {
		time.Sleep(10 * time.Millisecond)
	}
	if got > before+12 {
		t.Errorf("the heap grew from %d to %d MB, want at most 12 more", before, got)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	results := map[string]string{}
	for len(results) < 5 {
		_, b, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("after the results %v: %v", results, err)
		}
		var r struct {
			ID     string
			Status int
			Body   json.RawMessage
		}
		if json.Unmarshal(b, &r) == nil && r.ID != "" {
			results[r.ID] = fmt.Sprint(r.Status, len(r.Body) > 1<<20)
		}
	}
	if s := fmt.Sprint(results); s != "map[large:200 true large0:200 true large1:499 false large2:499 false large3:499 false]" {
		t.Error(s)
	}
}

// A frame whose answer waits behind a large result holds up the read loop, and with it the pongs: the node does not take
// that for a dead link.
func TestFrameDuringSlowResult(t *testing.T) {
	t.Parallel()
	_, c, _ := slowLink(t, 1<<20, func(l *Link) { l.PingEvery = 2 * time.Second })
	write(t, c, map[string]any{"type": TypeRecipes})
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for _, want := range []string{TypeResult, TypeRecipeSt} {
		_, b, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("no %s: %v", want, err)
		}
		if !strings.Contains(string(b[:min(len(b), 99)]), `"`+want+`"`) {
			t.Errorf("%.99s, want %s", b, want)
		}
	}
}

// A message that stops moving, or takes too long in all, ends the connection, and the node connects again.
func TestStuckResultEndsLink(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		rate       int
		stall, max time.Duration
	}{
		"no progress": {1 << 30, time.Second, time.Minute}, // the hub reads nothing
		"too slow":    {1 << 20, time.Minute, 2 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			h, conn, _ := slowLink(t, c.rate, func(l *Link) { l.writeStall, l.writeMax = c.stall, c.max })
			if name == "too slow" {
				go func() { _, _, _ = conn.Read(context.Background()) }()
			}
			select {
			case <-h.conns:
			case <-time.After(15 * time.Second):
				t.Error("the node keeps the connection")
			}
		})
	}
}
