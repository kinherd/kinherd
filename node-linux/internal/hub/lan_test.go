// SPDX-License-Identifier: Apache-2.0

package hub

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"kinherd.dev/hub/node-linux/internal/probe"
)

func TestCleanLAN(t *testing.T) {
	pin := strings.Repeat("AB:", 31) + "AB"
	got := CleanLAN([]Endpoint{
		{URL: "wss://192.168.20.20:8443", CertSHA256: pin},
		{URL: "ws://192.168.20.20:8080"},                   // clear text: never
		{URL: "https://192.168.20.20:8443"},                // not a WebSocket URL
		{URL: "wss://u:p@hub.lan/"},                        // user info
		{URL: "wss://hub.lan/x?y=1"},                       // query
		{URL: "wss://hub.lan", CertSHA256: "abc"},          // bad pin
		{URL: "wss://192.168.20.20:8443/v1/nodes/connect"}, // duplicate URL
		{URL: "wss://hub.lan:8443/v1/nodes/connect"},
	})
	want := []Endpoint{{URL: "wss://192.168.20.20:8443/v1/nodes/connect", CertSHA256: strings.Repeat("ab", 32)}, {URL: "wss://hub.lan:8443/v1/nodes/connect"}}
	if !SameEndpoints(got, want) {
		t.Fatalf("got %+v", got)
	}
	if c := Candidates(Endpoint{URL: "wss://pub"}, want); len(c) != 3 || c[0] != want[0] || c[2].URL != "wss://pub" {
		t.Fatalf("candidates %+v", c)
	}
}

// tlsHub is a TLS hub (as a LAN listener with a self-signed certificate) that welcomes every connection and
// serves /healthz; up=false makes it refuse everything.
type tlsHub struct {
	srv   *httptest.Server
	up    atomic.Bool
	conns atomic.Int32
	mu    sync.Mutex
	live  []*websocket.Conn
}

// down refuses new connections and drops the live ones.
func (h *tlsHub) down() {
	h.up.Store(false)
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, c := range h.live {
		c.CloseNow()
	}
	h.live = nil
}

func newTLSHub(t *testing.T) *tlsHub {
	h := &tlsHub{}
	h.up.Store(true)
	h.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !h.up.Load() {
			http.Error(w, "down", 503)
			return
		}
		if r.URL.Path == "/healthz" {
			w.Write([]byte(`{"ok":true}`))
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		h.conns.Add(1)
		h.mu.Lock()
		h.live = append(h.live, c)
		h.mu.Unlock()
		ctx := r.Context()
		if _, _, err := c.Read(ctx); err != nil { // hello
			return
		}
		c.Write(ctx, websocket.MessageText, []byte(`{"type":"welcome","hub":"lan-hub","heartbeatSec":30,"node":"box"}`))
		for {
			if _, _, err := c.Read(ctx); err != nil {
				return
			}
		}
	}))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *tlsHub) endpoint() Endpoint {
	s := sha256.Sum256(h.srv.Certificate().Raw)
	return Endpoint{URL: "wss" + strings.TrimPrefix(h.srv.URL, "https") + "/v1/nodes/connect", CertSHA256: hex.EncodeToString(s[:])}
}

func waitState(t *testing.T, l *Link, f func(LinkStatus) bool, what string) LinkStatus {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second) // a polite close waits up to 5 s for the (silent) fake hub
	for time.Now().Before(deadline) {
		if s := l.Status(); f(s) {
			return s
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s: %+v", what, l.Status())
	return LinkStatus{}
}

func TestLANFirstThenPublicFallbackAndFailback(t *testing.T) {
	lan := newTLSHub(t)
	pub := newHub(t)
	ep := lan.endpoint()
	be := &fakeBackend{}
	var learned atomic.Value
	l := &Link{URL: pub.url(), Token: "sk-kinherd-node", Name: "box", AppVersion: "test", Backend: be, MaxInFlight: 1,
		LAN: []Endpoint{ep}, OnLAN: func(e []Endpoint) { learned.Store(e) }, FailbackEvery: 100 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go l.Run(ctx)

	// 1. the LAN endpoint is up: it is used first
	s := waitState(t, l, func(s LinkStatus) bool { return s.State == StateConnected }, "LAN connection")
	if s.Via != "lan" || s.URL != ep.URL || s.HubName != "lan-hub" {
		t.Fatalf("first connection %+v", s)
	}
	// the LAN hub's welcome had no lan field: the node forgets the list (the hub stopped advertising it)
	if e, _ := learned.Load().([]Endpoint); len(e) != 0 {
		t.Fatalf("learned %+v", e)
	}

	// 2. the LAN listener goes away: the next round uses the public URL, whose welcome advertises the LAN again
	lan.down()
	c := <-pub.conns
	if hello := readJSON(t, c); hello["type"] != "hello" {
		t.Fatalf("hello %v", hello)
	}
	write(t, c, map[string]any{"type": "welcome", "hub": "pub-hub", "heartbeatSec": 30, "node": "box", "lan": []map[string]string{{"url": ep.URL, "certSha256": ep.CertSHA256}, {"url": "ws://192.168.1.1:8095"}}})
	s = waitState(t, l, func(s LinkStatus) bool { return s.State == StateConnected && s.Via == "public" }, "public fallback")
	if s.HubName != "pub-hub" {
		t.Fatalf("fallback %+v", s)
	}
	waitState(t, l, func(LinkStatus) bool { e, _ := learned.Load().([]Endpoint); return len(e) == 1 }, "LAN list from the public welcome")
	if e := learned.Load().([]Endpoint); e[0] != ep {
		t.Fatalf("learned %+v (the ws:// entry must be dropped)", e)
	}
	go func() { // keep reading like a hub, so the node's polite close on failback is answered, not waited out (5 s)
		for {
			if _, _, err := c.Read(ctx); err != nil {
				return
			}
		}
	}()

	// 3. the LAN listener is back: the link fails back to it on its own
	before := lan.conns.Load()
	lan.up.Store(true)
	s = waitState(t, l, func(s LinkStatus) bool { return s.State == StateConnected && s.Via == "lan" }, "failback to LAN")
	if lan.conns.Load() <= before {
		t.Fatal("no new LAN connection")
	}
}

func TestLANWrongPinFallsBackToPublic(t *testing.T) {
	lan := newTLSHub(t)
	pub := newHub(t)
	ep := lan.endpoint()
	ep.CertSHA256 = strings.Repeat("00", 32) // a different certificate (e.g. someone else's LAN): never send the token
	l := &Link{URL: pub.url(), Token: "sk-kinherd-node", Name: "box", AppVersion: "test", Backend: &fakeBackend{}, LAN: []Endpoint{ep}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go l.Run(ctx)
	c := <-pub.conns
	readJSON(t, c)
	if lan.conns.Load() != 0 {
		t.Fatal("the link upgraded on a LAN endpoint whose certificate does not match the pin")
	}
	if Reachable(ctx, ep, time.Second) {
		t.Fatal("Reachable ignores the pin")
	}
}

func TestLANUnreachableIsQuick(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close() // nothing listens: connection refused
	pub := newHub(t)
	l := &Link{URL: pub.url(), Token: "sk-kinherd-node", Name: "box", AppVersion: "test", Backend: &fakeBackend{},
		LAN: []Endpoint{{URL: "wss://" + addr + "/v1/nodes/connect"}}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	start := time.Now()
	go l.Run(ctx)
	select {
	case <-pub.conns:
	case <-time.After(3 * time.Second):
		t.Fatal("no fallback to the public URL")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("fallback took %s (no backoff between candidates)", d)
	}
}

func TestStaleLANListUsesDiscovery(t *testing.T) {
	lan := newTLSHub(t) // the hub, now at a new address/port
	pub := newHub(t)
	ep := lan.endpoint()
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	stale := Endpoint{URL: "wss://" + ln.Addr().String() + "/v1/nodes/connect", CertSHA256: ep.CertSHA256} // remembered, now dead
	ln.Close()
	var asked atomic.Int32
	l := &Link{URL: pub.url(), Token: "sk-kinherd-node", Name: "box", AppVersion: "test", Backend: &fakeBackend{}, LAN: []Endpoint{stale},
		Discover: func(context.Context) []Endpoint {
			asked.Add(1)
			// a spoofed announcement with another certificate, a clear-text one, and the real hub
			return []Endpoint{{URL: "wss://10.9.9.9:8443/v1/nodes/connect", CertSHA256: strings.Repeat("00", 32)}, {URL: "ws://10.9.9.8:8443"}, ep}
		}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go l.Run(ctx)
	s := waitState(t, l, func(s LinkStatus) bool { return s.State == StateConnected }, "connection via the discovered endpoint")
	if s.Via != "lan" || s.URL != ep.URL || asked.Load() != 1 {
		t.Fatalf("status %+v, discover asked %d", s, asked.Load())
	}
	select {
	case <-pub.conns:
		t.Fatal("fell back to the public URL although discovery found the hub")
	default:
	}
}

func TestDiscoveredLANNeedsAKnownPin(t *testing.T) {
	pin := strings.Repeat("ab", 32)
	found := []Endpoint{{URL: "wss://192.168.1.20:8443", CertSHA256: pin}, {URL: "wss://192.168.1.21:8443", CertSHA256: strings.Repeat("cd", 32)},
		{URL: "wss://192.168.1.22:8443"}, {URL: "wss://192.168.1.10:8443/v1/nodes/connect", CertSHA256: pin}}
	known := []Endpoint{{URL: "wss://192.168.1.10:8443/v1/nodes/connect", CertSHA256: pin}}
	got := DiscoveredLAN(found, known, known)
	if len(got) != 1 || got[0].URL != "wss://192.168.1.20:8443/v1/nodes/connect" {
		t.Fatalf("got %+v", got)
	}
	if got := DiscoveredLAN(found, nil, nil); got != nil { // no pin learned over an authenticated link: no trust
		t.Fatalf("without known pins: %+v", got)
	}
	if got := DiscoveredLAN(found, []Endpoint{{URL: "wss://x"}}, nil); got != nil {
		t.Fatalf("known endpoint without pin: %+v", got)
	}
}

func TestCheckDiscoveredAnswer(t *testing.T) {
	lanURL := "https://192.168.20.20:8443"
	for ws, ok := range map[string]bool{"wss://192.168.20.20:8443/v1/nodes/connect": true, "wss://ai.example.com/v1/nodes/connect": true,
		"ws://192.168.20.20:8080/v1/nodes/connect": false, "ws://ai.example.com/v1/nodes/connect": false, "https://x/v1": false, "nope": false} {
		if err := CheckDiscoveredAnswer(lanURL, ws); (err == nil) != ok {
			t.Errorf("%s: err %v", ws, err)
		}
	}
}

// An impostor that announces the real hub's fingerprint but holds another certificate never gets the pairing
// request: the pairing client is pinned to the confirmed fingerprint.
func TestPairingPinnedToConfirmedFingerprint(t *testing.T) {
	var got atomic.Int32
	impostor := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got.Add(1) }))
	defer impostor.Close()
	confirmed := strings.Repeat("ab", 32) // the real hub's certificate, as the user confirmed it
	p := &Pairer{HTTP: HTTPClient(confirmed, 5*time.Second), Hub: impostor.URL}
	if _, err := p.StartDevice(context.Background(), "pi", probe.Facts{}); err == nil || got.Load() != 0 {
		t.Fatalf("pairing reached a server with another certificate (err %v, requests %d)", err, got.Load())
	}
	real := sha256.Sum256(impostor.Certificate().Raw)
	p.HTTP = HTTPClient(hex.EncodeToString(real[:]), 5*time.Second)
	_, _ = p.StartDevice(context.Background(), "pi", probe.Facts{})
	if got.Load() != 1 {
		t.Fatal("the pinned client does not reach the server holding the pinned certificate")
	}
}
