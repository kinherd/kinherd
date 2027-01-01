// SPDX-License-Identifier: Apache-2.0

package hub

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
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

// slowBackend answers the run "large" with 8 MB and holds the others until block is closed.
type slowBackend struct{ *fakeBackend }

func (b slowBackend) Run(_ context.Context, _, _ string, body []byte) (int, json.RawMessage, int) {
	if string(body) == "large" {
		return 200, json.RawMessage(`"` + strings.Repeat("a", 8<<20) + `"`), 0
	}
	<-b.block
	return 200, json.RawMessage(`{}`), 0
}

// slowLink is a connected node that uploads rate bytes a second. The result of its run "large" is on its way.
func slowLink(t *testing.T, rate int, set func(*Link)) (h *fakeHub, c *websocket.Conn, finish func()) {
	h = newHub(t)
	be := slowBackend{&fakeBackend{block: make(chan struct{})}}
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
