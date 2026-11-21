// SPDX-License-Identifier: Apache-2.0

package nodes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
)

// A caller that goes away mid-run must not mark the HTTPS-registered node down, count it as a node failure, or
// make the hub retry the other candidates with the dead context.
func TestCanceledCallerDoesNotBlameRegisteredNodes(t *testing.T) {
	started := make(chan struct{}, 4)
	var runs atomic.Int32
	slow := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/run") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
			return
		}
		runs.Add(1)
		started <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-time.After(time.Second):
		}
	}))
	defer slow.Close()
	sum := sha256.Sum256(slow.Certificate().Raw)
	pin := hex.EncodeToString(sum[:])
	m := NewManager(Config{HubName: "hub", Offline: 90 * time.Second, MaxInFlight: 2})
	var status atomic.Int32
	m.OnRun = func(_, _ string, st int, _ time.Duration) { status.Store(int32(st)) }
	for _, name := range []string{"tv1", "tv2"} {
		reg := Registration{Name: name, URL: slow.URL, CertSha256: pin, CallbackToken: "cb-0123456789abcdef0123456789abcdef0123456789",
			Models: []protocol.Model{{ID: "yolo", Version: "2", Task: "image-classification", State: "loaded"}}}
		if _, e := m.Register(name, 0, "127.0.0.1", reg); e != nil {
			t.Fatal(e)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-started; cancel() }()
	_, err := m.Run(ctx, "yolo", "image/jpeg", []byte("img"))
	if !isCode(err, apierr.ClientClosed) {
		t.Fatalf("want client_closed_request, got %v", err)
	}
	for _, s := range m.Snapshot() {
		if !s.Online || s.Failures != 0 {
			t.Fatalf("a canceled caller was blamed on node %s: online=%v failures=%d", s.Name, s.Online, s.Failures)
		}
	}
	if n := runs.Load(); n != 1 {
		t.Fatalf("canceled run was retried on other nodes: %d runs", n)
	}
	if st := status.Load(); st != int32(apierr.ClientClosed.Status) {
		t.Fatalf("OnRun status %d, want %d", st, apierr.ClientClosed.Status)
	}
}

// The same over WebSocket: no failure counted, no retry on the other node, and a 499 rather than a 504.
func TestCanceledCallerDoesNotBlameWebSocketNodes(t *testing.T) {
	m := NewManager(Config{HubName: "hub"})
	srv := hub(t, m)
	var hits atomic.Int32
	started := make(chan struct{}, 4)
	for _, n := range []string{"a", "b"} {
		startNode(t, srv, fakenode.Options{Token: n, Handle: func(c *websocket.Conn, run protocol.Run) (protocol.Result, bool) {
			hits.Add(1)
			started <- struct{}{}
			return protocol.Result{}, false // never answers
		}})
	}
	waitFor(t, "nodes", func() bool { return len(m.Snapshot()) == 2 })
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-started; cancel() }()
	if _, err := m.Run(ctx, "stub-embed", "image/jpeg", []byte("x")); !isCode(err, apierr.ClientClosed) {
		t.Fatalf("want client_closed_request, got %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("canceled run was retried: %d", hits.Load())
	}
	for _, s := range m.Snapshot() {
		if s.Failures != 0 || !s.Online {
			t.Fatalf("a canceled caller was blamed on node %s: online=%v failures=%d", s.Name, s.Online, s.Failures)
		}
	}
}

// A caller already gone before any node is tried: still 499, still no blame.
func TestPreCanceledCallerTriesNoRetry(t *testing.T) {
	m := NewManager(Config{HubName: "hub"})
	srv := hub(t, m)
	var hits atomic.Int32
	for _, n := range []string{"a", "b"} {
		startNode(t, srv, fakenode.Options{Token: n, Handle: func(c *websocket.Conn, run protocol.Run) (protocol.Result, bool) {
			hits.Add(1)
			return protocol.Result{}, false
		}})
	}
	waitFor(t, "nodes", func() bool { return len(m.Snapshot()) == 2 })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := m.Run(ctx, "stub-embed", "image/jpeg", []byte("x")); !isCode(err, apierr.ClientClosed) {
		t.Fatalf("want client_closed_request, got %v", err)
	}
	for _, s := range m.Snapshot() {
		if s.Failures != 0 {
			t.Fatalf("node %s blamed for a canceled caller: failures=%d", s.Name, s.Failures)
		}
	}
}
