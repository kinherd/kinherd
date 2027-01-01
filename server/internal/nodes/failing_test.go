// SPDX-License-Identifier: Apache-2.0

package nodes

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/protocol"
)

// answerT answers every run with status after d.
type answerT struct {
	status atomic.Int32
	d      time.Duration
	calls  atomic.Int32
}

func (a *answerT) run(context.Context, string, string, []byte) (Answer, error) {
	a.calls.Add(1)
	time.Sleep(a.d)
	return Answer{Status: int(a.status.Load()), Body: []byte(`{}`)}, nil
}
func (a *answerT) close(int, string) {}

// attachAnswer attaches a node that offers "m" in state and answers every run with status.
func attachAnswer(t *testing.T, m *Manager, name, state string, status int32, ewma float64) *answerT {
	t.Helper()
	x := &answerT{}
	x.status.Store(status)
	n := &Node{Name: name, Source: SourceWebSocket, t: x}
	if _, _, err := m.attach(n, []protocol.Model{{ID: "m", State: state}}); err != nil {
		t.Fatal(err)
	}
	if ewma > 0 {
		n.ewma["m"] = ewma
	}
	return x
}

func runN(m *Manager, n int) (ok int) {
	for range n {
		if r, err := m.Run(context.Background(), "m", "image/jpeg", []byte("x")); err == nil && r.Status == 200 {
			ok++
		}
	}
	return ok
}

// A node that answers every request with 500 or 502 has no measured latency; that must not make it the first choice.
func TestFailingNodeIsTriedLast(t *testing.T) {
	for _, status := range []int32{500, 502} {
		now := time.Now()
		m := NewManager(Config{HubName: "hub"})
		m.SetClock(func() time.Time { return now })
		bad := attachAnswer(t, m, "bad", "loaded", status, 0)
		good := attachAnswer(t, m, "good", "unloaded", 200, 50)
		if ok := runN(m, 50); ok != 49 || bad.calls.Load() != 1 || good.calls.Load() != 49 {
			t.Errorf("%d: %d of 50 served, failing node %d, healthy node %d; want 49, 1, 49", status, ok, bad.calls.Load(), good.calls.Load())
		}
		// It gets another chance later, and its place back once it serves.
		now = now.Add(failedFor)
		bad.status.Store(200)
		if ok := runN(m, 2); ok != 2 || bad.calls.Load() != 3 {
			t.Errorf("%d: recovered node got %d of 2 requests (%d served)", status, bad.calls.Load()-1, ok)
		}
	}
	// Alone, it is asked as before.
	m := NewManager(Config{HubName: "hub"})
	bad := attachAnswer(t, m, "bad", "loaded", 500, 0)
	if runN(m, 3); bad.calls.Load() != 3 {
		t.Errorf("the only node got %d of 3 requests", bad.calls.Load())
	}
}

// A busy healthy node with a free slot still goes before an idle one that fails.
func TestFailingIdleNodeNotBeforeBusyHealthy(t *testing.T) {
	m := NewManager(Config{HubName: "hub", MaxInFlight: 2})
	bad := attachAnswer(t, m, "bad", "loaded", 500, 0)
	good := attachAnswer(t, m, "good", "loaded", 200, 50)
	runN(m, 1)
	good.d = 200 * time.Millisecond
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); runN(m, 1) }()
	waitFor(t, "first run", func() bool { return good.calls.Load() == 1 })
	if ok := runN(m, 1); ok != 1 || bad.calls.Load() != 1 {
		t.Errorf("the second request went to the failing node (%d calls)", bad.calls.Load())
	}
	wg.Wait()
}

// A node that reports it could not load the model is asked only when no other node has it.
func TestModelInStateErrorIsTriedLast(t *testing.T) {
	m := NewManager(Config{HubName: "hub"})
	bad := attachAnswer(t, m, "a", "error", 503, 0)
	attachAnswer(t, m, "b", "unloaded", 200, 50)
	if ok := runN(m, 10); ok != 10 || bad.calls.Load() != 0 {
		t.Errorf("%d of 10 served, the node in state error got %d", ok, bad.calls.Load())
	}
}

// Nodes answer a run with 200 or an error (400-599); another status is a bad answer, whatever came with it.
func TestOddStatusIsABadAnswer(t *testing.T) {
	m := NewManager(Config{HubName: "hub"})
	x := attachAnswer(t, m, "n", "loaded", 200, 0)
	for status, want := range map[int32]int{200: 200, 400: 400, 415: 415, 503: 503, 599: 599, -1: 502, 0: 502, 100: 502, 199: 502, 201: 502, 204: 502, 304: 502, 399: 502, 600: 502} {
		x.status.Store(status)
		r, err := m.Run(context.Background(), "m", "image/jpeg", []byte("x"))
		if err != nil || r.Status != want || (r.Body == nil) != (int(status) != want) {
			t.Errorf("status %d: got %d %s %v, want %d", status, r.Status, r.Body, err, want)
		}
	}
}
