// SPDX-License-Identifier: Apache-2.0

package nodes

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"kinherd.dev/hub/server/internal/protocol"
)

// stopHub serves m's sessions under a context the test cancels, as the server does when it stops.
func stopHub(t *testing.T, m *Manager) (dial func() *websocket.Conn, cancel context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.ServeWS(ctx, w, r, "a", 7, "127.0.0.1", WSConfig{HeartbeatSec: 30})
	}))
	t.Cleanup(func() { cancel(); srv.Close() })
	return func() *websocket.Conn {
		c, _, err := websocket.Dial(context.Background(), "ws"+srv.URL[len("http"):], nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.CloseNow() })
		return c
	}, cancel
}

// At a stop every node reads the close code, one still in its handshake too, and no session works after the wait.
func TestStopTellsEveryNode(t *testing.T) {
	for range 10 {
		m := NewManager(Config{HubName: "hub"})
		var stopped atomic.Bool
		var late atomic.Int32
		m.OnSeen = func(int64, time.Time) {
			if stopped.Load() {
				late.Add(1)
			}
		}
		dial, cancel := stopHub(t, m)
		node, silent := dial(), dial()
		if err := node.Write(context.Background(), websocket.MessageText, []byte(`{"type":"hello","models":[{"id":"m"}]}`)); err != nil {
			t.Fatal(err)
		}
		if _, _, err := node.Read(context.Background()); err != nil { // welcome
			t.Fatal(err)
		}
		waitFor(t, "both sessions", func() bool { return pendingCount(m) == 2 })
		codes := make(chan websocket.StatusCode, 2)
		for _, c := range []*websocket.Conn{node, silent} {
			go func() { _, _, err := c.Read(context.Background()); codes <- websocket.CloseStatus(err) }()
		}
		m.CloseAll(protocol.CloseHubStops, "hub shutting down")
		if !m.WaitSessions(5 * time.Second) {
			t.Error("sessions still open after the wait")
		}
		stopped.Store(true)
		cancel()
		for range 2 {
			if c := <-codes; c != protocol.CloseHubStops {
				t.Errorf("close code %d, want %d", c, protocol.CloseHubStops)
			}
		}
		if late.Load() != 0 {
			t.Error("a session stored its last-seen time after the wait")
		}
	}
}

// A node that does not answer the close holds the stop up for maxSessionWait only.
func TestStopWaitIsBounded(t *testing.T) {
	m := NewManager(Config{HubName: "hub"})
	dial, _ := stopHub(t, m)
	dial() // never reads
	waitFor(t, "the session", func() bool { return pendingCount(m) == 1 })
	m.CloseAll(protocol.CloseHubStops, "hub shutting down")
	start := time.Now()
	ended := m.WaitSessions(20 * time.Second)
	if d := time.Since(start); ended || d > maxSessionWait+time.Second {
		t.Errorf("waited %v (all ended: %v), want about %v", d, ended, maxSessionWait)
	}
}
