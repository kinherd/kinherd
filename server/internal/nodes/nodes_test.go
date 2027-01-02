// SPDX-License-Identifier: Apache-2.0

package nodes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
)

// keyIDs maps test node names to fake key ids (0 = none).
var keyIDs = map[string]int64{"rev": 7, "rev2": 8}

// hub starts an httptest server whose /v1/nodes/connect names each node after its bearer token.
func hub(t *testing.T, m *Manager) *httptest.Server {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		m.ServeWS(ctx, w, r, name, keyIDs[name], "127.0.0.1", WSConfig{HeartbeatSec: 30, Ping: time.Second, HelloTimeout: time.Second})
	}))
	srv.Config.ConnState = func(c net.Conn, s http.ConnState) {
		if s == http.StateNew {
			_ = c.(*net.TCPConn).SetWriteBuffer(64 << 10) // see newSlowNode
		}
	}
	srv.Start()
	t.Cleanup(func() { cancel(); srv.Close() })
	return srv
}

func startNode(t *testing.T, srv *httptest.Server, o fakenode.Options) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	o.HubURL = srv.URL
	go func() { _ = fakenode.Run(ctx, o) }()
	t.Cleanup(cancel)
	return cancel
}

func waitFor(t *testing.T, what string, f func() bool) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if f() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestWebSocketRoundTrip(t *testing.T) {
	m := NewManager(Config{HubName: "hub", MaxInFlight: 2})
	var bench atomic.Value
	m.OnBenchmark = func(n *Node, b protocol.Benchmark) { bench.Store(b) }
	srv := hub(t, m)
	var welcome atomic.Value
	p50 := 4.2
	startNode(t, srv, fakenode.Options{Token: "tv", Name: "Living Room TV", HeartbeatEvery: 50 * time.Millisecond,
		Device:    protocol.Device{Manufacturer: "TCL", Model: "Smart TV Pro", SoC: "MT9689", OS: "Android 14", RAMMB: 2458, Accelerators: []string{"npu"}},
		Benchmark: []protocol.BenchResult{{Model: "stub-embed", Version: "1", Backend: "stub-cpu", Status: "works", P50MS: &p50}},
		OnWelcome: func(w protocol.Welcome) { welcome.Store(w) }})
	waitFor(t, "node", func() bool { return m.Has("stub-embed") })
	w := welcome.Load().(protocol.Welcome)
	if w.Hub != "hub" || w.HeartbeatSec != 30 || w.Node != "tv" {
		t.Fatalf("welcome %+v", w)
	}
	r, err := m.Run(context.Background(), "stub-embed", "image/jpeg", []byte("jpeg-bytes"))
	if err != nil || r.Status != 200 || r.Node != "tv" {
		t.Fatalf("run: %v %+v", err, r)
	}
	var body struct {
		Output struct{ Embedding []float64 } `json:"output"`
	}
	if json.Unmarshal(r.Body, &body) != nil || len(body.Output.Embedding) != 8 {
		t.Fatalf("body %s", r.Body)
	}
	snap := m.Snapshot()
	if len(snap) != 1 || snap[0].Label != "Living Room TV" || snap[0].Device.SoC != "MT9689" || snap[0].Source != SourceWebSocket || snap[0].Served != 1 {
		t.Fatalf("snapshot %+v", snap)
	}
	if snap[0].LatencyMS["stub-embed"] <= 0 {
		t.Fatal("no latency recorded")
	}
	waitFor(t, "benchmark", func() bool { return bench.Load() != nil })
	if b := bench.Load().(protocol.Benchmark); len(b.Results) != 1 || *b.Results[0].P50MS != 4.2 {
		t.Fatalf("benchmark %+v", b)
	}
	// unknown model on the node: its error passes through unchanged
	r, err = m.Run(context.Background(), "stub-embed", "text/plain", []byte("hello"))
	if err != nil || r.Status != 415 {
		t.Fatalf("want node's 415, got %v %+v", err, r)
	}
	if _, err := m.Run(context.Background(), "nope", "image/jpeg", []byte("x")); !isCode(err, apierr.ModelNotFound) {
		t.Fatalf("want model_not_found, got %v", err)
	}
}

func isCode(err error, c apierr.Code) bool {
	var re *RunError
	return errors.As(err, &re) && re.Code == c
}

func TestFailoverOnDisconnect(t *testing.T) {
	m := NewManager(Config{HubName: "hub", MaxInFlight: 2})
	srv := hub(t, m)
	var hits atomic.Int32
	// "a" is preferred (loaded) but drops the connection when asked to run.
	startNode(t, srv, fakenode.Options{Token: "a", Models: []protocol.Model{{ID: "m", Version: "1", Task: "image-embedding", State: "loaded"}},
		Handle: func(c *websocket.Conn, run protocol.Run) (protocol.Result, bool) {
			hits.Add(1)
			c.CloseNow()
			return protocol.Result{}, false
		}})
	startNode(t, srv, fakenode.Options{Token: "b", Models: []protocol.Model{{ID: "m", Version: "1", Task: "image-embedding", State: "unloaded"}}})
	waitFor(t, "two nodes", func() bool { return len(m.Snapshot()) == 2 })
	r, err := m.Run(context.Background(), "m", "image/png", []byte("png"))
	if err != nil || r.Node != "b" || r.Status != 200 || hits.Load() != 1 {
		t.Fatalf("want failover to b: %v %+v hits=%d", err, r, hits.Load())
	}
}

func TestDisconnectWithoutAlternativeIs503(t *testing.T) {
	m := NewManager(Config{HubName: "hub"})
	srv := hub(t, m)
	startNode(t, srv, fakenode.Options{Token: "a", Handle: func(c *websocket.Conn, run protocol.Run) (protocol.Result, bool) {
		c.CloseNow()
		return protocol.Result{}, false
	}})
	waitFor(t, "node", func() bool { return m.Has("stub-embed") })
	_, err := m.Run(context.Background(), "stub-embed", "image/jpeg", []byte("x"))
	if !isCode(err, apierr.Unavailable) {
		t.Fatalf("want 503 unavailable, got %v", err)
	}
}

func TestTimeoutIsNotRetried(t *testing.T) {
	m := NewManager(Config{HubName: "hub"})
	srv := hub(t, m)
	var hits atomic.Int32
	for _, n := range []string{"a", "b"} {
		startNode(t, srv, fakenode.Options{Token: n, Handle: func(c *websocket.Conn, run protocol.Run) (protocol.Result, bool) {
			hits.Add(1)
			return protocol.Result{}, false // never answers
		}})
	}
	waitFor(t, "nodes", func() bool { return len(m.Snapshot()) == 2 })
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	if _, err := m.Run(ctx, "stub-embed", "image/jpeg", []byte("x")); !isCode(err, apierr.Timeout) {
		t.Fatalf("want timeout, got %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("timeout was retried: %d", hits.Load())
	}
}

func TestMaxInFlightAndBusy(t *testing.T) {
	m := NewManager(Config{HubName: "hub", MaxInFlight: 1, QueueWait: 100 * time.Millisecond})
	srv := hub(t, m)
	startNode(t, srv, fakenode.Options{Token: "slow", Latency: 400 * time.Millisecond})
	waitFor(t, "node", func() bool { return m.Has("stub-embed") })
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = m.Run(context.Background(), "stub-embed", "image/jpeg", []byte{byte(i)})
		}(i)
		time.Sleep(20 * time.Millisecond)
	}
	wg.Wait()
	if errs[0] != nil || !isCode(errs[1], apierr.Busy) {
		t.Fatalf("want ok + busy, got %v / %v", errs[0], errs[1])
	}
	// with a longer queue wait the second request waits for the slot instead
	m.cfg.QueueWait = 2 * time.Second
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = m.Run(context.Background(), "stub-embed", "image/jpeg", []byte{byte(i)})
		}(i)
	}
	wg.Wait()
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("queued requests failed: %v %v", errs[0], errs[1])
	}
}

type fakeT struct{ calls atomic.Int32 }

func (f *fakeT) run(context.Context, string, string, []byte) (Answer, error) {
	f.calls.Add(1)
	return Answer{Status: 200, Body: []byte(`{}`)}, nil
}
func (f *fakeT) close(int, string) {}

func TestRoutingPreference(t *testing.T) {
	m := NewManager(Config{HubName: "hub"})
	add := func(name, state string, ewma float64) {
		n := &Node{Name: name, Source: SourceWebSocket, t: &fakeT{}}
		_, _, _ = m.attach(n, []protocol.Model{{ID: "m", State: state}})
		if ewma > 0 {
			n.ewma["m"] = ewma
		}
	}
	add("fast-unloaded", "unloaded", 1)
	add("slow-loaded", "loaded", 500)
	add("quick-loaded", "loaded", 20)
	add("new-loaded", "loaded", 0) // unknown latency counts as fastest so it gets measured
	_, nodes, _ := m.Model("m")
	want := []string{"new-loaded", "quick-loaded", "slow-loaded", "fast-unloaded"}
	if strings.Join(nodes, ",") != strings.Join(want, ",") {
		t.Fatalf("order %v, want %v", nodes, want)
	}
	cat := m.Catalog()
	if len(cat) != 1 || len(cat[0].Nodes) != 4 {
		t.Fatalf("catalog %+v", cat)
	}
}

func TestBadHelloClosed(t *testing.T) {
	m := NewManager(Config{HubName: "hub"})
	srv := hub(t, m)
	c, _, err := websocket.Dial(context.Background(), fakenode.URL(srv.URL), &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer x"}}})
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Write(context.Background(), websocket.MessageText, []byte(`{"type":"heartbeat"}`))
	_, _, err = c.Read(context.Background())
	if websocket.CloseStatus(err) != protocol.CloseBadHello {
		t.Fatalf("want close %d, got %v", protocol.CloseBadHello, err)
	}
}

func TestReconnectReplacesSession(t *testing.T) {
	m := NewManager(Config{HubName: "hub"})
	srv := hub(t, m)
	cancel1 := startNode(t, srv, fakenode.Options{Token: "tv", Name: "first"})
	waitFor(t, "first", func() bool { s := m.Snapshot(); return len(s) == 1 && s[0].Label == "first" })
	startNode(t, srv, fakenode.Options{Token: "tv", Name: "second"})
	waitFor(t, "second", func() bool { s := m.Snapshot(); return len(s) == 1 && s[0].Label == "second" })
	cancel1()
	time.Sleep(50 * time.Millisecond)
	if s := m.Snapshot(); len(s) != 1 || s[0].Label != "second" {
		t.Fatalf("old session removed the new one: %+v", s)
	}
}

func TestHTTPSRegisteredNode(t *testing.T) {
	const cb = "cb-0123456789abcdef0123456789abcdef0123456789"
	var gotHop, gotAuth atomic.Value
	node := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHop.Store(r.Header.Get("X-Gateway-Hop"))
		gotAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":{"id":"yolo","version":"2"},"output":{"labels":[]},"ms":3,"backend":"npu","servedBy":"tv"}`))
	}))
	defer node.Close()
	sum := sha256.Sum256(node.Certificate().Raw)
	pin := hex.EncodeToString(sum[:])
	now := time.Now()
	m := NewManager(Config{HubName: "hub", Offline: 90 * time.Second})
	m.SetClock(func() time.Time { return now })
	reg := Registration{Name: "Living Room TV", URL: node.URL, CertSha256: pin, CallbackToken: cb, Version: "0.2-nnapi",
		Models: []protocol.Model{{ID: "yolo", Version: "2", Task: "image-classification", State: "loaded"}}, Capacity: map[string]any{"queueSize": 4.0, "x": "str"}}
	ans, rerr := m.Register("tv", 0, "127.0.0.1", reg)
	if rerr != nil || !ans.OK || ans.Node != "tv" || ans.TTLSeconds != 90 || ans.IntervalSeconds != 30 {
		t.Fatalf("register: %v %+v", rerr, ans)
	}
	r, err := m.Run(context.Background(), "yolo", "image/jpeg", []byte("img"))
	if err != nil || r.Status != 200 || gotHop.Load() != "1" || gotAuth.Load() != "Bearer "+cb {
		t.Fatalf("run: %v %+v hop=%v", err, r, gotHop.Load())
	}
	s := m.Snapshot()[0]
	if s.Source != SourceRegistered || s.Capacity["queueSize"] != 4 || len(s.Capacity) != 1 || s.Label != "Living Room TV" {
		t.Fatalf("snapshot %+v", s)
	}
	// validation, as on the phone hub
	for _, c := range []struct {
		name, ip string
		mut      func(*Registration)
		want     apierr.Code
	}{
		{"hub", "127.0.0.1", func(*Registration) {}, apierr.Conflict},
		{"tv", "10.0.0.9", func(*Registration) {}, apierr.BadRequest},
		{"tv", "127.0.0.1", func(r *Registration) { r.URL = "http://127.0.0.1:1" }, apierr.BadRequest},
		{"tv", "127.0.0.1", func(r *Registration) { r.URL += "/path" }, apierr.BadRequest},
		{"tv", "127.0.0.1", func(r *Registration) { r.CallbackToken = "short" }, apierr.BadRequest},
		{"tv", "127.0.0.1", func(r *Registration) { r.CertSha256 = "abc" }, apierr.BadRequest},
		{"tv", "127.0.0.1", func(r *Registration) { r.Models = nil }, apierr.BadRequest},
		{"tv", "127.0.0.1", func(r *Registration) { r.Models = []protocol.Model{{ID: "Bad ID"}} }, apierr.BadRequest},
	} {
		rr := reg
		c.mut(&rr)
		if _, e := m.Register(c.name, 0, c.ip, rr); e == nil || e.Code != c.want {
			t.Errorf("%s/%s: want %s, got %v", c.name, c.ip, c.want.Name, e)
		}
	}
	// a wrong pin is a transport failure → no other node → 503
	bad := reg
	bad.CertSha256 = strings.Repeat("ab", 32)
	if _, e := m.Register("tv", 0, "127.0.0.1", bad); e != nil {
		t.Fatal(e)
	}
	if _, err := m.Run(context.Background(), "yolo", "image/jpeg", []byte("img")); !isCode(err, apierr.Unavailable) {
		t.Fatalf("wrong pin: want unavailable, got %v", err)
	}
	if m.Has("yolo") {
		t.Fatal("node still routable after a transport failure")
	}
	// the next heartbeat brings it back; 91 s of silence drops it
	if _, e := m.Register("tv", 0, "127.0.0.1", reg); e != nil || !m.Has("yolo") {
		t.Fatal("heartbeat did not restore the node")
	}
	now = now.Add(91 * time.Second)
	if m.Has("yolo") || len(m.Snapshot()) != 0 {
		t.Fatal("silent node not dropped")
	}
}

func TestRegisterConflictsWithWebSocketNode(t *testing.T) {
	m := NewManager(Config{HubName: "hub"})
	_, _, _ = m.attach(&Node{Name: "tv", Source: SourceWebSocket, t: &fakeT{}}, nil)
	_, e := m.Register("tv", 0, "127.0.0.1", Registration{URL: "https://127.0.0.1:9443", CertSha256: strings.Repeat("a", 64),
		CallbackToken: strings.Repeat("c", 40), Models: []protocol.Model{}})
	if e == nil || e.Code != apierr.Conflict {
		t.Fatalf("want conflict, got %v", e)
	}
}

func pendingCount(m *Manager) int { m.mu.Lock(); defer m.mu.Unlock(); return len(m.pending) }

func TestRevokeDuringHandshakeClosesSession(t *testing.T) {
	m := NewManager(Config{HubName: "hub"})
	srv := hub(t, m)
	c, _, err := websocket.Dial(context.Background(), fakenode.URL(srv.URL), &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer rev"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	waitFor(t, "handshaking session", func() bool { return pendingCount(m) == 1 })
	if n := m.RevokeKey(7); n != 1 {
		t.Fatalf("revoke closed %d sessions, want the handshaking one", n)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _, err = c.Read(ctx)
	if websocket.CloseStatus(err) != CloseRevoked {
		t.Fatalf("want close %d, got %v", CloseRevoked, err)
	}
	// a hello sent after the revoke can never attach, and neither can a reconnect
	ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	err = fakenode.Run(ctx2, fakenode.Options{HubURL: srv.URL, Token: "rev"})
	if err == nil || m.Has("stub-embed") {
		t.Fatalf("revoked key reconnected: %v", err)
	}
	if _, e := m.Register("rev", 7, "127.0.0.1", Registration{}); e == nil || e.Code != apierr.Forbidden {
		t.Fatalf("HTTPS registration with a revoked key: %v", e)
	}
}

func TestAttachRechecksRevocation(t *testing.T) {
	m := NewManager(Config{HubName: "hub"})
	m.RevokeKey(9)
	if _, _, err := m.attach(&Node{Name: "x", KeyID: 9, t: &fakeT{}}, nil); !errors.Is(err, ErrRevoked) {
		t.Fatalf("attach after revoke: %v", err)
	}
}

func TestRevalidationClosesRevokedSession(t *testing.T) {
	m := NewManager(Config{HubName: "hub"})
	srv := hub(t, m)
	startNode(t, srv, fakenode.Options{Token: "rev2"})
	waitFor(t, "node", func() bool { return m.Has("stub-embed") })
	var revoked atomic.Bool
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.StartRevalidation(ctx, 50*time.Millisecond, func(id int64) KeyState {
		if id == 8 && revoked.Load() {
			return KeyRevoked
		}
		return KeyActive
	})
	time.Sleep(120 * time.Millisecond)
	if !m.Has("stub-embed") {
		t.Fatal("valid session dropped")
	}
	revoked.Store(true) // revoked in the store behind the manager's back
	waitFor(t, "revalidation to close the session", func() bool { return !m.Has("stub-embed") && pendingCount(m) == 0 })
}

type closeT struct {
	fakeT
	code atomic.Int32
}

func (c *closeT) close(code int, _ string) { c.code.Store(int32(code)) }

// One live connection per node key: a second node holding the same key (under another name) replaces the first.
func TestOneConnectionPerNodeKey(t *testing.T) {
	m := NewManager(Config{HubName: "hub", MaxNodes: 4})
	first := &closeT{}
	if _, _, err := m.attach(&Node{Name: "alice.tv", KeyID: 5, t: first}, nil); err != nil {
		t.Fatal(err)
	}
	other := &closeT{}
	if _, _, err := m.attach(&Node{Name: "alice.phone", KeyID: 6, t: other}, nil); err != nil {
		t.Fatal(err)
	}
	old, also, err := m.attach(&Node{Name: "alice.living-room", KeyID: 5, t: &closeT{}}, nil)
	if err != nil || old != nil || len(also) != 1 || also[0].Name != "alice.tv" {
		t.Fatalf("attach: %v %v %v", old, also, err)
	}
	names := map[string]bool{}
	for _, n := range m.Snapshot() {
		names[n.Name] = true
	}
	if names["alice.tv"] || !names["alice.living-room"] || !names["alice.phone"] {
		t.Fatalf("nodes %v", names)
	}
}

// A key disabled or revoked between the authentication of the request and the session closes the session at once; a
// disabled one may connect again later.
func TestSessionLooksTheKeyUpAgain(t *testing.T) {
	m := NewManager(Config{HubName: "hub"})
	var state atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.ServeWS(context.Background(), w, r, "tv", 7, "127.0.0.1", WSConfig{KeyState: func(int64) KeyState { return KeyState(state.Load()) }})
	}))
	defer srv.Close()
	for _, st := range []KeyState{KeyDisabled, KeyRevoked} {
		state.Store(int32(st))
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := fakenode.Run(ctx, fakenode.Options{HubURL: srv.URL})
		cancel()
		if websocket.CloseStatus(err) != CloseRevoked || m.Has("stub-embed") {
			t.Errorf("state %d: %v", st, err)
		}
	}
	state.Store(int32(KeyActive))
	startNode(t, srv, fakenode.Options{})
	waitFor(t, "the node", func() bool { return m.Has("stub-embed") })
}

// The same for a registration: the node of a key disabled or revoked meanwhile does not stay, and a disabled one may
// register again later.
func TestRegisterLooksTheKeyUpAgain(t *testing.T) {
	m := NewManager(Config{HubName: "hub", Offline: 90 * time.Second})
	state := KeyActive
	reg := Registration{URL: "https://127.0.0.1:9443", CertSha256: strings.Repeat("a", 64), CallbackToken: strings.Repeat("c", 40),
		Models: []protocol.Model{{ID: "yolo", Version: "2", Task: "image-classification", State: "loaded"}}, KeyState: func(int64) KeyState { return state }}
	for _, c := range []struct {
		state KeyState
		ok    bool
	}{{KeyDisabled, false}, {KeyActive, true}, {KeyRevoked, false}, {KeyActive, false}} {
		m.DisconnectKey(7) // what switching the account off does to the nodes attached before
		state = c.state
		_, e := m.Register("tv", 7, "127.0.0.1", reg)
		if (e == nil) != c.ok || e != nil && e.Code != apierr.Forbidden || m.Has("yolo") != c.ok {
			t.Errorf("state %d: %v, online %v", c.state, e, m.Has("yolo"))
		}
	}
}

// A key disconnected between a session's hello and its place among the nodes keeps that session out: it is being closed,
// which takes seconds when the node does not answer. The next session of the key gets in.
func TestDisconnectBeforeTheNodeIsAttached(t *testing.T) {
	m := NewManager(Config{HubName: "hub", MaxNodes: 4})
	session := func() *wsSession {
		s := &wsSession{}
		s.once.Do(func() {}) // no connection to close
		m.pending[s] = 7
		return s
	}
	s := session()
	if n := m.DisconnectKey(7); n != 1 {
		t.Fatalf("%d sessions closed, want 1", n)
	}
	if _, _, err := m.attach(&Node{Name: "tv", KeyID: 7, t: s}, nil); !errors.Is(err, ErrRevoked) || len(m.nodes) != 0 {
		t.Errorf("attached after the disconnect: %v, %d nodes", err, len(m.nodes))
	}
	if _, _, err := m.attach(&Node{Name: "tv", KeyID: 7, t: session()}, nil); err != nil {
		t.Errorf("the next session: %v", err)
	}
}
