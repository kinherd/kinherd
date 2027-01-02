// SPDX-License-Identifier: Apache-2.0

package hub

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"kinherd.dev/hub/node-linux/internal/probe"
	"kinherd.dev/hub/node-linux/internal/trust"
)

type fakeBackend struct {
	mu       sync.Mutex
	paused   bool
	frames   []string
	welcomes []Welcome
	block    chan struct{}
	due      func() []BenchResult // instead of none when nobody asked
	unsent   chan []BenchResult
}

func (b *fakeBackend) Models(serving bool) []Model {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.paused {
		return nil
	}
	be := "xnnpack-cpu"
	return []Model{{ID: "m1", Version: "1", Task: "image-classification", Backend: &be, State: "loaded"}}
}
func (b *fakeBackend) Queue() int { return 0 }
func (b *fakeBackend) Run(ctx context.Context, model, ct string, body []byte) (int, json.RawMessage, int) {
	if b.block != nil {
		<-b.block
	}
	if model != "m1" {
		return 404, ErrorBody("model_not_found", "no "+model), 0
	}
	out, _ := json.Marshal(map[string]any{"model": map[string]string{"id": "m1", "version": "1"}, "output": map[string]any{"echo": string(body)}})
	return 200, out, 0
}
func (b *fakeBackend) DueBenchmarks(onDemand bool) []BenchResult {
	if !onDemand {
		if b.due != nil {
			return b.due()
		}
		return nil
	}
	p := 1.5
	be := "xnnpack-cpu"
	return []BenchResult{{Model: "m1", Version: "1", Backend: &be, Status: "works", P50MS: &p, P95MS: &p, Samples: 5}}
}
func (b *fakeBackend) BenchmarksUnsent(lost []BenchResult) { b.unsent <- lost }
func (b *fakeBackend) Welcomed(w Welcome) {
	b.mu.Lock()
	b.welcomes = append(b.welcomes, w)
	b.mu.Unlock()
}
func (b *fakeBackend) Frame(typ string, data []byte, send func(any) error) {
	b.mu.Lock()
	b.frames = append(b.frames, typ)
	b.mu.Unlock()
	if typ == TypeRecipes {
		_ = send(RecipeStatus{Type: TypeRecipeSt, Recipe: "r", Version: 1, Status: "skipped"})
	}
}

// fakeHub accepts one node connection and hands the test the conn.
type fakeHub struct {
	srv   *httptest.Server
	conns chan *websocket.Conn
	auth  atomic.Value
}

func newHub(t *testing.T) *fakeHub {
	h := &fakeHub{conns: make(chan *websocket.Conn, 4)}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.auth.Store(r.Header.Get("Authorization"))
		if r.Header.Get("Authorization") == "Bearer revoked" {
			http.Error(w, `{"error":{"code":"unauthorized"}}`, 401)
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		c.SetReadLimit(1 << 20)
		h.conns <- c
		<-r.Context().Done()
	}))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *fakeHub) url() string {
	return "ws" + strings.TrimPrefix(h.srv.URL, "http") + "/v1/nodes/connect"
}

func readJSON(t *testing.T, c *websocket.Conn) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		_, b, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		var m map[string]any
		json.Unmarshal(b, &m)
		if m["type"] == "heartbeat" {
			continue
		}
		return m
	}
}

func write(t *testing.T, c *websocket.Conn, v any) {
	b, _ := json.Marshal(v)
	if err := c.Write(context.Background(), websocket.MessageText, b); err != nil {
		t.Fatal(err)
	}
}

func TestLinkFraming(t *testing.T) {
	h := newHub(t)
	be := &fakeBackend{}
	pr := &probe.Probe{ProbeVersion: 1}
	l := &Link{URL: h.url(), Token: "sk-kinherd-node", Name: "box", AppVersion: "test", Backend: be, MaxInFlight: 1,
		Device: probe.Facts{Manufacturer: "Raspberry Pi", Model: "5", SoC: "brcm,bcm2712", OS: "Linux 6.6", RAMMB: 8000, Accelerators: []string{"cpu"}},
		Probe:  func() *probe.Probe { return pr }}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go l.Run(ctx)
	c := <-h.conns
	if h.auth.Load() != "Bearer sk-kinherd-node" {
		t.Errorf("auth header = %v", h.auth.Load())
	}
	hello := readJSON(t, c)
	if hello["type"] != "hello" || hello["name"] != "box" || hello["device"].(map[string]any)["manufacturer"] != "Raspberry Pi" ||
		hello["probe"].(map[string]any)["probeVersion"].(float64) != 1 || len(hello["models"].([]any)) != 1 {
		t.Fatalf("hello = %v", hello)
	}
	m := hello["models"].([]any)[0].(map[string]any)
	if m["backend"] != "xnnpack-cpu" || m["state"] != "loaded" {
		t.Errorf("model = %v", m)
	}
	write(t, c, map[string]any{"type": "welcome", "hub": "test-hub", "heartbeatSec": 30, "node": "box-1", "maxInFlight": 4, "pending": true})
	deadline := time.Now().Add(2 * time.Second)
	for l.Status().State != StateConnected && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if s := l.Status(); s.HubName != "test-hub" || s.NodeName != "box-1" || !s.Pending {
		t.Errorf("status = %+v", s)
	}

	// a run with a string id
	write(t, c, map[string]any{"type": "run", "id": "r1", "model": "m1", "contentType": "image/jpeg", "bodyB64": base64.StdEncoding.EncodeToString([]byte("hi"))})
	res := readJSON(t, c)
	if res["type"] != "result" || res["id"] != "r1" || res["status"].(float64) != 200 || res["body"].(map[string]any)["output"].(map[string]any)["echo"] != "hi" {
		t.Errorf("result = %v", res)
	}
	// unknown model passes the node's error through
	write(t, c, map[string]any{"type": "run", "id": 7, "model": "nope", "bodyB64": "aGk="})
	if res := readJSON(t, c); res["id"].(float64) != 7 || res["status"].(float64) != 404 {
		t.Errorf("404 result = %v", res)
	}
	// bad base64 → 400; no id → dropped
	write(t, c, map[string]any{"type": "run", "id": "r2", "model": "m1", "bodyB64": "%%%"})
	if res := readJSON(t, c); res["status"].(float64) != 400 {
		t.Errorf("bad base64 = %v", res)
	}
	write(t, c, map[string]any{"type": "run", "model": "m1", "bodyB64": "aGk="})
	// beyond maxInFlight → 429 busy at once
	be.block = make(chan struct{})
	write(t, c, map[string]any{"type": "run", "id": "a", "model": "m1", "bodyB64": "aGk="})
	time.Sleep(50 * time.Millisecond)
	write(t, c, map[string]any{"type": "run", "id": "b", "model": "m1", "bodyB64": "aGk="})
	if res := readJSON(t, c); res["id"] != "b" || res["status"].(float64) != 429 || res["retryAfter"].(float64) != 1 {
		t.Errorf("busy = %v", res)
	}
	close(be.block)
	if res := readJSON(t, c); res["id"] != "a" || res["status"].(float64) != 200 {
		t.Errorf("unblocked = %v", res)
	}
	be.block = nil
	// on-demand benchmark
	write(t, c, map[string]any{"type": "benchmark"})
	if b := readJSON(t, c); b["type"] != "benchmark" || b["results"].([]any)[0].(map[string]any)["status"] != "works" {
		t.Errorf("benchmark = %v", b)
	}
	// recipes go to the backend, which answers
	write(t, c, map[string]any{"type": "recipes", "recipes": []any{}})
	if st := readJSON(t, c); st["type"] != "recipeStatus" || st["status"] != "skipped" {
		t.Errorf("recipeStatus = %v", st)
	}
	// approval clears pending
	write(t, c, map[string]any{"type": "approval", "status": "approved"})
	time.Sleep(50 * time.Millisecond)
	if l.Status().Pending {
		t.Error("still pending after approval")
	}
	// pausing: a nudge sends a heartbeat with no models
	be.mu.Lock()
	be.paused = true
	be.mu.Unlock()
	l.Nudge()
	ctx2, c2 := context.WithTimeout(context.Background(), 3*time.Second)
	defer c2()
	for {
		_, b, err := c.Read(ctx2)
		if err != nil {
			t.Fatal("no heartbeat after nudge")
		}
		var hb Heartbeat
		json.Unmarshal(b, &hb)
		if hb.Type == "heartbeat" {
			if hb.Models == nil || len(hb.Models) != 0 {
				t.Errorf("paused heartbeat models = %v (want [])", string(b))
			}
			break
		}
	}
	// revocation: close 4401 → slow reconnect
	c.Close(websocket.StatusCode(CloseRevoked), "revoked")
	deadline = time.Now().Add(2 * time.Second)
	for l.Status().State != StateBackoff && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	s := l.Status()
	if s.State != StateBackoff || !strings.Contains(s.LastError, "was removed there, pair again; if its account is switched off, the node connects again") || time.Until(s.RetryAt) < 25*time.Second {
		t.Errorf("after 4401: %+v", s)
	}
}

func TestBackoff(t *testing.T) {
	for n, want := range map[int][2]time.Duration{0: {time.Second, time.Second}, 1: {time.Second, 2 * time.Second}, 3: {4 * time.Second, 8 * time.Second}, 10: {30 * time.Second, 60 * time.Second}} {
		for i := 0; i < 50; i++ {
			if d := Backoff(n); d < want[0] || d > want[1] {
				t.Errorf("Backoff(%d) = %v", n, d)
			}
		}
	}
}

func TestPin(t *testing.T) {
	if Origin("wss://AI.example.org:443/v1/nodes/connect") != "https://ai.example.org" || Origin("ws://10.0.0.2:8095/x") != "https://10.0.0.2:8095" || Origin("nope") != "" {
		t.Error("origin")
	}
	p := &Pin{Pair: "https://10.0.0.2:8095", Link: "https://ai.example.org"}
	if p.CheckRepoint("http://10.0.0.2:8095", "") != nil || p.CheckRepoint("https://evil.example", "") == nil {
		t.Error("repoint")
	}
	pc := &Pin{Pair: "https://h", Link: "https://h", CertSHA256: strings.Repeat("a", 64)}
	if pc.CheckRepoint("https://h", "") == nil || pc.CheckRepoint("https://h", strings.Repeat("a", 64)) != nil {
		t.Error("cert pin must not be dropped")
	}
	if CheckAnswer(nil, "https://h:8095", "wss://h:8095/v1/nodes/connect") != nil || CheckAnswer(nil, "https://h", "wss://evil/v1/nodes/connect") == nil ||
		CheckAnswer(p, "https://10.0.0.2:8095", "wss://ai.example.org/v1/nodes/connect") != nil || CheckAnswer(nil, "https://h", "https://h/x") == nil {
		t.Error("answer")
	}
	if p.CheckLink("wss://ai.example.org/v1/nodes/connect", "") != nil || p.CheckLink("wss://10.0.0.3/v1", "") == nil {
		t.Error("link")
	}
}

// TestCheckAnswerKeepsTLS: a code redeemed over https:// is refused a ws:// answer for the same origin, which would
// send the node token in clear text; a plain http:// hub (LAN or dev) may still answer ws://. Pins made before keep
// matching: Origin and the stored pin are unchanged.
func TestCheckAnswerKeepsTLS(t *testing.T) {
	p := &Pin{Pair: "https://10.0.0.2:8095", Link: "https://ai.example.org"}
	for _, c := range []struct {
		pin       *Pin
		hub, ws   string
		wantError bool
	}{
		{nil, "https://h", "ws://h/v1/nodes/connect", true},
		{nil, "https://h:8095", "ws://h:8095/v1/nodes/connect", true},
		{nil, "HTTPS://h", "WS://h/v1/nodes/connect", true},
		{p, "https://10.0.0.2:8095", "ws://ai.example.org/v1/nodes/connect", true},
		{nil, "https://h", "wss://h/v1/nodes/connect", false},
		{nil, "http://h:8095", "ws://h:8095/v1/nodes/connect", false},
		{nil, "http://h:8095", "wss://h:8095/v1/nodes/connect", false},
		{p, "http://10.0.0.2:8095", "wss://ai.example.org/v1/nodes/connect", false},
	} {
		if err := CheckAnswer(c.pin, c.hub, c.ws); (err != nil) != c.wantError {
			t.Errorf("CheckAnswer(%v, %s, %s) = %v, want error %t", c.pin, c.hub, c.ws, err, c.wantError)
		}
	}
	// a pin stored by an earlier pairing (https:// hub, wss:// link) still matches its hub on re-pair and connect
	old := Pin{Pair: "https://ai.example.org", Link: "https://ai.example.org"}
	if Origin("https://ai.example.org") != old.Pair || old.CheckRepoint("https://ai.example.org", "") != nil ||
		CheckAnswer(&old, "https://ai.example.org", "wss://ai.example.org/v1/nodes/connect") != nil ||
		old.CheckLink("wss://ai.example.org/v1/nodes/connect", "") != nil {
		t.Error("an existing pin no longer matches its hub")
	}
}

func TestDeviceFlow(t *testing.T) {
	var polls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		switch r.URL.Path {
		case "/v1/nodes/pair/device":
			if body["device"].(map[string]any)["manufacturer"] != "Generic" {
				w.WriteHeader(400)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"deviceCode": strings.Repeat("d", 64), "userCode": "K7TQ3MZA", "verificationUrl": "http://hub/admin/pair",
				"expiresIn": 900, "interval": 5, "publishers": []string{"9f5f41fe560113f7"}})
		case "/v1/nodes/pair/device/token":
			switch polls.Add(1) {
			case 1:
				w.Header().Set("Retry-After", "5")
				w.WriteHeader(428)
				w.Write([]byte(`{"error":{"code":"authorization_pending","message":"wait"}}`))
			case 2:
				w.Header().Set("Retry-After", "10")
				w.WriteHeader(429)
				w.Write([]byte(`{"error":{"code":"slow_down","message":"slower"}}`))
			default:
				json.NewEncoder(w).Encode(map[string]any{"nodeToken": "sk-aigw-x", "name": "box", "hubName": "hub", "wsUrl": "ws://hub/v1/nodes/connect",
					"hub": "http://hub", "pending": false, "publishers": []any{}})
			}
		}
	}))
	defer srv.Close()
	var slept []time.Duration
	p := &Pairer{HTTP: srv.Client(), Hub: srv.URL, Sleep: func(_ context.Context, d time.Duration) error { slept = append(slept, d); return nil }}
	a, err := p.StartDevice(context.Background(), "box", probe.Facts{Manufacturer: "Generic"})
	if err != nil || FormatUserCode(a.UserCode) != "K7TQ-3MZA" {
		t.Fatalf("start: %v %+v", err, a)
	}
	r, err := p.PollDevice(context.Background(), a, nil)
	if err != nil || r.NodeToken != "sk-aigw-x" {
		t.Fatalf("poll: %v", err)
	}
	if len(slept) != 3 || slept[0] != 5*time.Second || slept[1] != 5*time.Second || slept[2] != 10*time.Second {
		t.Errorf("waits = %v (want 5s 5s 10s: slow_down adds 5 s)", slept)
	}

	deny := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(403)
		w.Write([]byte(`{"error":{"code":"access_denied","message":"no"}}`))
	}))
	defer deny.Close()
	p2 := &Pairer{HTTP: deny.Client(), Hub: deny.URL, Sleep: func(context.Context, time.Duration) error { return nil }}
	if _, err := p2.PollDevice(context.Background(), a, nil); !errors.Is(err, ErrDenied) {
		t.Errorf("denied: %v", err)
	}
}

// A gateway's answer while the hub restarts does not end the pairing; the request's end still does.
func TestDeviceFlowSurvivesGatewayErrors(t *testing.T) {
	var polls atomic.Int32
	down := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if polls.Add(1) < 3 || !down {
			http.Error(w, "<html>bad gateway</html>", http.StatusBadGateway)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"nodeToken": "sk-aigw-x", "wsUrl": "ws://hub/v1/nodes/connect"})
	}))
	defer srv.Close()
	p := &Pairer{HTTP: srv.Client(), Hub: srv.URL, Sleep: func(context.Context, time.Duration) error { return nil }}
	a := &DeviceAuth{DeviceCode: strings.Repeat("d", 64), Interval: 5, ExpiresIn: 900}
	if r, err := p.PollDevice(context.Background(), a, nil); err != nil || r.NodeToken != "sk-aigw-x" || polls.Load() != 3 {
		t.Fatalf("after %d polls: %+v, %v", polls.Load(), r, err)
	}
	down, a.ExpiresIn = false, 0
	if _, err := p.PollDevice(context.Background(), a, nil); !errors.Is(err, ErrExpired) {
		t.Fatalf("a hub that stays down: %v", err)
	}
}

func TestSelectPublishers(t *testing.T) {
	pub, _, _ := ed25519.GenerateKey(nil)
	good := trust.Key{KeyID: trust.KeyID(pub), PublicKey: base64.StdEncoding.EncodeToString(pub)}
	other, _, _ := ed25519.GenerateKey(nil)
	unlisted := trust.Key{KeyID: trust.KeyID(other), PublicKey: base64.StdEncoding.EncodeToString(other)}
	forged := trust.Key{KeyID: trust.KeyID(pub), PublicKey: base64.StdEncoding.EncodeToString(other)} // listed id, wrong key
	acc, unc, miss := SelectPublishers([]trust.Key{forged, good, unlisted}, []string{good.KeyID, "0123456789abcdef"})
	if len(acc) != 1 || acc[0] != good || len(unc) != 1 || unc[0] != unlisted || len(miss) != 1 || miss[0] != "0123456789abcdef" {
		t.Errorf("acc %v unc %v miss %v", acc, unc, miss)
	}
	if _, err := ParsePayload(`{"v":1,"hub":"https://ai.example.org","code":"K7TQ3MZA","publishers":["9f5f41fe560113f7"]}`); err != nil {
		t.Error(err)
	}
	if _, err := ParsePayload(`{"v":2,"hub":"x"}`); err == nil {
		t.Error("bad payload accepted")
	}
}

// TestLinkOnJob: every finished or refused job updates the counters and calls OnJob (status.json is written then).
func TestLinkOnJob(t *testing.T) {
	h := newHub(t)
	var calls atomic.Int32
	l := &Link{URL: h.url(), Token: "sk-kinherd-node", Name: "box", AppVersion: "test", Backend: &fakeBackend{}, MaxInFlight: 1,
		OnJob: func() { calls.Add(1) }}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go l.Run(ctx)
	c := <-h.conns
	readJSON(t, c) // hello
	write(t, c, map[string]any{"type": "welcome", "hub": "test-hub", "heartbeatSec": 30, "node": "box", "maxInFlight": 4})
	write(t, c, map[string]any{"type": "run", "id": "ok", "model": "m1", "bodyB64": "aGk="})
	readJSON(t, c)
	write(t, c, map[string]any{"type": "run", "id": "bad", "model": "nope", "bodyB64": "aGk="})
	readJSON(t, c)
	deadline := time.Now().Add(2 * time.Second)
	for calls.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if s := l.Status(); s.Served != 1 || s.Failed != 1 || calls.Load() != 2 {
		t.Fatalf("served %d failed %d, OnJob calls %d", s.Served, s.Failed, calls.Load())
	}
}

// Benchmark results that the link could not send go back to the backend.
func TestLinkGivesUnsentBenchmarksBack(t *testing.T) {
	h := newHub(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	be := &fakeBackend{unsent: make(chan []BenchResult, 1)}
	nan := math.NaN() // JSON has no NaN, so this send always fails; one on a link that just ended can still succeed
	be.due = func() []BenchResult { return []BenchResult{{Model: "m1", Version: "1", Status: "works", P50MS: &nan}} }
	l := &Link{URL: h.url(), Token: "sk-kinherd-node", Name: "box", AppVersion: "test", Backend: be, MaxInFlight: 1}
	go l.Run(ctx)
	c := <-h.conns
	readJSON(t, c) // hello
	write(t, c, map[string]any{"type": "welcome", "hub": "test-hub", "heartbeatSec": 30, "node": "box"})
	select {
	case lost := <-be.unsent:
		if len(lost) != 1 || lost[0].Model != "m1" {
			t.Errorf("given back: %+v", lost)
		}
	case <-time.After(5 * time.Second):
		t.Error("nothing given back")
	}
}
