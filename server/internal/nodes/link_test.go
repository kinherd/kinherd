// SPDX-License-Identifier: Apache-2.0

package nodes

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/coder/websocket"

	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
)

// slowNode is a connected node whose link the test reads by hand (model "m", named after token).
type slowNode struct {
	t   *testing.T
	c   *websocket.Conn
	ctx context.Context
}

// newSlowNode connects one. Both ends of its connection hold little, so the hub's write of a 1 MB run waits until the
// node reads. A run that is larger than the usual buffers takes the race detector seconds to encode on a busy machine.
func newSlowNode(t *testing.T, m *Manager) *slowNode {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	srv := hub(t, m)
	tr := &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err == nil {
			err = c.(*net.TCPConn).SetReadBuffer(64 << 10)
		}
		return c, err
	}}
	c, _, err := websocket.Dial(ctx, "ws"+srv.URL[len("http"):], &websocket.DialOptions{HTTPClient: &http.Client{Transport: tr},
		HTTPHeader: map[string][]string{"Authorization": {"Bearer slow"}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.CloseNow() })
	c.SetReadLimit(64 << 20)
	n := &slowNode{t, c, ctx}
	n.send(protocol.Hello{Type: protocol.TypeHello, Name: "slow", Features: []string{protocol.FeatureCancel}, Models: []protocol.Model{{ID: "m", Version: "1", State: "loaded"}}})
	if _, _, err := c.Read(ctx); err != nil { // welcome
		t.Fatal(err)
	}
	link := m.WSNodes()[0].t.(*wsSession)
	waitFor(t, "the end of the welcome", func() bool { return len(link.wmu) == 0 }) // after this a held wmu is the test's own write
	return n
}

func (n *slowNode) send(v any) {
	b, _ := json.Marshal(v)
	if err := n.c.Write(n.ctx, websocket.MessageText, b); err != nil {
		n.t.Logf("node write: %v", err)
	}
}

// run reads up to the next run frame (an empty one when the link ended).
func (n *slowNode) run() protocol.Run { return n.next(protocol.TypeRun) }

// next reads up to the next frame of type typ; only the fields it shares with a run frame are filled.
func (n *slowNode) next(typ string) protocol.Run {
	for {
		_, data, err := n.c.Read(n.ctx)
		if err != nil {
			return protocol.Run{}
		}
		var r protocol.Run
		if json.Unmarshal(data, &r) == nil && r.Type == typ {
			return r
		}
	}
}

func (n *slowNode) answer(r protocol.Run) {
	n.send(protocol.Result{Type: protocol.TypeResult, ID: r.ID, Status: 200, Body: json.RawMessage(`{}`)})
}

type runOutcome struct {
	r   Routed
	err error
}

func startRun(ctx context.Context, m *Manager, body []byte) chan runOutcome {
	ch := make(chan runOutcome, 1)
	go func() { r, err := m.Run(ctx, "m", "image/jpeg", body); ch <- runOutcome{r, err} }()
	return ch
}

// A caller that goes away while its large frame is being written must not take the node's other runs with it.
func TestCancelDuringWriteKeepsLink(t *testing.T) {
	m := NewManager(Config{HubName: "hub", MaxInFlight: 2})
	n := newSlowNode(t, m)
	a := startRun(context.Background(), m, []byte("small"))
	ra := n.run()
	bctx, bcancel := context.WithCancel(context.Background())
	b := startRun(bctx, m, make([]byte, 1<<20))
	_, rd, err := n.c.Reader(n.ctx) // the large frame has begun to arrive; until the node reads on, the write blocks
	if err != nil {
		t.Fatal(err)
	}
	bcancel()
	time.Sleep(200 * time.Millisecond)
	go func() {
		n.answer(ra)
		_, _ = io.Copy(io.Discard, rd)
		for n.run().ID != "" {
		}
	}()
	select {
	case o := <-a:
		if o.err != nil || o.r.Status != 200 {
			t.Errorf("the other caller's run: %v %+v, want its answer", o.err, o.r.Answer)
		}
	case <-time.After(5 * time.Second):
		t.Error("the other caller's run never ended")
	}
	if o := <-b; o.err == nil {
		t.Error("the cancelled run succeeded")
	}
	if !m.Has("m") {
		t.Error("one caller's cancel disconnected the node")
	}
}

// A message whose context ends while it waits behind a large one is given up; the link stays.
func TestCancelWhileWaitingToWriteKeepsLink(t *testing.T) {
	const rounds = 10
	dead := 0
	for range rounds {
		m := NewManager(Config{HubName: "hub", MaxInFlight: 2})
		n := newSlowNode(t, m)
		b := startRun(context.Background(), m, make([]byte, 1<<20))
		link := m.WSNodes()[0].t.(*wsSession)
		waitFor(t, "the large write", func() bool { return len(link.wmu) == 1 })
		sent := make(chan error, 1)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel()
		go func() { sent <- link.send(ctx, []byte(`{"type":"x"}`)) }()
		<-ctx.Done() // only now does the node read, however late the sender started
		time.Sleep(30 * time.Millisecond)
		go func() { n.answer(n.run()); n.run() }()
		if o := <-b; o.err != nil || o.r.Status != 200 {
			dead++
		}
		if <-sent == nil {
			t.Error("the waiting message was sent after its context ended")
		}
		n.c.CloseNow()
	}
	if dead > 0 {
		t.Errorf("the link was closed in %d of %d rounds", dead, rounds)
	}
}

// recordedConn keeps what was read from it.
type recordedConn struct {
	net.Conn
	got *bytes.Buffer
}

func (c recordedConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	c.got.Write(b[:n])
	return n, err
}

// A large message goes out in pieces of 256 KB (docs/NODE_PROTOCOL.md): larger ones hold up a ping on a slow link,
// smaller ones cost CPU for each.
func TestLargeMessagePieces(t *testing.T) {
	m := NewManager(Config{HubName: "hub"})
	srv := hub(t, m)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var got bytes.Buffer
	tr := &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		return recordedConn{c, &got}, err
	}}
	c, _, err := websocket.Dial(ctx, "ws"+srv.URL[len("http"):], &websocket.DialOptions{HTTPClient: &http.Client{Transport: tr},
		HTTPHeader: map[string][]string{"Authorization": {"Bearer slow"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	c.SetReadLimit(64 << 20)
	n := &slowNode{t, c, ctx}
	n.send(protocol.Hello{Type: protocol.TypeHello, Name: "slow", Models: []protocol.Model{{ID: "m", Version: "1", State: "loaded"}}})
	if _, _, err := c.Read(ctx); err != nil { // welcome
		t.Fatal(err)
	}
	b := startRun(ctx, m, make([]byte, 3<<20)) // 4 MB in base64
	n.answer(n.run())
	if o := <-b; o.err != nil {
		t.Fatal(o.err)
	}
	_, frames, _ := bytes.Cut(got.Bytes(), []byte("\r\n\r\n"))
	var pieces []int
	for len(frames) > 1 { // the hub's frames have no mask
		size, head := int(frames[1]), 2
		switch size {
		case 126:
			size, head = int(binary.BigEndian.Uint16(frames[2:])), 4
		case 127:
			size, head = int(binary.BigEndian.Uint64(frames[2:])), 10
		}
		if size >= 64<<10 {
			pieces = append(pieces, size)
		}
		frames = frames[min(len(frames), head+size):]
	}
	if len(pieces) < 16 || len(pieces) > 17 || slices.Max(pieces) != 256<<10 {
		t.Errorf("pieces of %v bytes, want 256 KB each", pieces)
	}
}

// A large frame may take longer than the stall limit as long as it moves. The node's keep-alive ping is answered
// meanwhile, and the cancel of another run reaches the node after it.
func TestPingDuringSlowWrite(t *testing.T) {
	m := NewManager(Config{HubName: "hub", MaxInFlight: 2})
	m.writeStall = 3 * time.Second
	n := newSlowNode(t, m)
	limit := time.AfterFunc(time.Minute, func() { n.c.CloseNow() })
	defer limit.Stop()
	actx, acancel := context.WithCancel(context.Background())
	defer acancel()
	startRun(actx, m, []byte("small"))
	ra := n.run()
	b := startRun(context.Background(), m, make([]byte, 3<<20))
	_, rd, err := n.c.Reader(n.ctx) // the large frame has begun to arrive
	if err != nil {
		t.Fatal(err)
	}
	acancel()
	pong := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(n.ctx, 30*time.Second)
		defer cancel()
		pong <- n.c.Ping(ctx)
	}()
	slow := time.Now().Add(7 * time.Second) // about 512 KB/s until then
	var all []byte
	buf := make([]byte, 256<<10)
	for {
		k, err := rd.Read(buf)
		all = append(all, buf[:k]...)
		if err != nil {
			break
		}
		if time.Now().Before(slow) {
			time.Sleep(time.Duration(k) * time.Second / (512 << 10))
		}
	}
	var r protocol.Run
	if err := json.Unmarshal(all, &r); err != nil {
		t.Fatalf("the node got %d bytes: %v", len(all), err)
	}
	canceled := make(chan string, 1)
	go func() { n.answer(r); canceled <- n.next(protocol.TypeCancel).ID; n.run() }()
	if o := <-b; o.err != nil || o.r.Status != 200 {
		t.Errorf("run: %v %+v", o.err, o.r.Answer)
	}
	select {
	case id := <-canceled:
		if id != ra.ID {
			t.Errorf("cancel for run %q, want %q", id, ra.ID)
		}
	case <-time.After(5 * time.Second):
		t.Error("the cancel never reached the node")
	}
	if err := <-pong; err != nil {
		t.Errorf("ping: %v", err)
	}
}

// A state frame whose sender stops waiting behind a large message still arrives, or the session ends: a node must not
// stay connected with an old revocation list.
func TestStateFrameArrivesOrLinkEnds(t *testing.T) {
	start := func(t *testing.T, stall time.Duration) (*Manager, *slowNode, chan runOutcome) {
		m := NewManager(Config{HubName: "hub"})
		m.writeStall = stall
		n := newSlowNode(t, m)
		b := startRun(context.Background(), m, make([]byte, 1<<20))
		link := m.WSNodes()[0].t.(*wsSession)
		waitFor(t, "the large write", func() bool { return len(link.wmu) == 1 })
		for _, id := range []string{"1", "2"} {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			if err := m.Send(ctx, "slow", []byte(`{"type":"revocations","id":"`+id+`"}`)); err == nil {
				t.Fatal("the frame went out before the large one ended")
			}
		}
		return m, n, b
	}
	t.Run("arrives", func(t *testing.T) {
		m, n, b := start(t, time.Minute)
		ctx, cancel := context.WithTimeout(n.ctx, 10*time.Second)
		defer cancel()
		n.ctx = ctx
		n.answer(n.run())
		for _, want := range []string{"1", "2"} {
			if got := n.next(protocol.TypeRevocations).ID; got != want {
				t.Fatalf("state frame %q, want %q", got, want)
			}
		}
		if o := <-b; o.err != nil || o.r.Status != 200 {
			t.Errorf("the large run: %v %+v", o.err, o.r.Answer)
		}
		if !m.Has("m") {
			t.Error("the node was disconnected")
		}
	})
	t.Run("link ends", func(t *testing.T) {
		m, _, b := start(t, 200*time.Millisecond) // the node reads nothing
		if o := <-b; o.err == nil {
			t.Error("the large run succeeded")
		}
		waitFor(t, "the end of the session", func() bool { return pendingCount(m) == 0 && !m.Has("m") })
	})
}

// A node can be reached as soon as it is attached, and its welcome is the first frame all the same: a node ends a
// connection that starts with anything else.
func TestWelcomeIsTheFirstFrame(t *testing.T) {
	m := NewManager(Config{HubName: "hub"})
	srv := hub(t, m)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	go func() { // somebody who sends whenever the node is there
		for ctx.Err() == nil {
			_ = m.Send(ctx, "tv", []byte(`{"type":"revocations"}`))
		}
	}()
	for range 50 {
		c, _, err := websocket.Dial(ctx, "ws"+srv.URL[len("http"):]+"/v1/nodes/connect", &websocket.DialOptions{HTTPHeader: map[string][]string{"Authorization": {"Bearer tv"}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Write(ctx, websocket.MessageText, []byte(`{"type":"hello","name":"tv"}`)); err != nil {
			t.Fatal(err)
		}
		_, b, err := c.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var f protocol.Envelope
		if json.Unmarshal(b, &f) != nil || f.Type != protocol.TypeWelcome {
			t.Fatalf("the first frame is %s", b)
		}
		_ = c.CloseNow()
	}
}

// What was meant for a connection that has ended does not go to the node's next one, which gets its own lists.
func TestNodeSendStaysOnItsConnection(t *testing.T) {
	m := NewManager(Config{HubName: "hub"})
	srv := hub(t, m)
	startNode(t, srv, fakenode.Options{Token: "tv"})
	waitFor(t, "the node", func() bool { return len(m.WSNodes()) == 1 })
	old := m.WSNodes()[0]
	got := make(chan string, 8)
	startNode(t, srv, fakenode.Options{Token: "tv", OnFrame: func(typ string, _ []byte) { got <- typ }})
	waitFor(t, "the next connection", func() bool { ns := m.WSNodes(); return len(ns) == 1 && ns[0] != old })
	if err := old.Send(context.Background(), []byte(`{"type":"old"}`)); err == nil {
		t.Error("sent on a connection that has ended")
	}
	if err := m.Send(context.Background(), "tv", []byte(`{"type":"new"}`)); err != nil {
		t.Fatal(err)
	}
	if typ := <-got; typ != "new" {
		t.Errorf("the next connection got the frame %q", typ)
	}
}

// A message that takes too long, or a link that stands still, ends the session wherever in the message it happens: a
// cut message would block every later one while pings keep the node looking alive.
func TestWriteLimitsDropLink(t *testing.T) {
	gone := func(t *testing.T, m *Manager, err error) {
		t.Helper()
		if err == nil {
			t.Fatal("the message was sent, want it cut")
		}
		for range 100 {
			if pendingCount(m) == 0 && !m.Has("m") {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("the node is still connected after its message was cut (%v)", err)
	}
	t.Run("total", func(t *testing.T) { // the node reads all the time
		// The library closes the connection itself only when the limit falls into a piece; 1 ns falls between them.
		for _, limit := range []time.Duration{1, 1, 1, 1, time.Millisecond, 5 * time.Millisecond} {
			m := NewManager(Config{HubName: "hub"})
			n := newSlowNode(t, m)
			go func() {
				for n.run().ID != "" {
				}
			}()
			l := m.WSNodes()[0].t.(*wsSession)
			s := &wsSession{c: l.c, wmu: l.wmu, closed: l.closed, ctx: l.ctx, cancelSession: l.cancelSession, writeStall: time.Minute, writeMax: limit}
			gone(t, m, s.write(context.Background(), make([]byte, 32<<20)))
		}
	})
	t.Run("stall", func(t *testing.T) {
		m := NewManager(Config{HubName: "hub"})
		m.writeStall = 200 * time.Millisecond
		newSlowNode(t, m) // reads nothing
		gone(t, m, (<-startRun(context.Background(), m, make([]byte, 32<<20))).err)
	})
}
