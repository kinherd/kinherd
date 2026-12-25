// SPDX-License-Identifier: Apache-2.0

package nodes

import (
	"context"
	"sync/atomic"
	"testing"

	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/sealing"
)

// statusT answers every run with one status.
type statusT struct {
	status int
	calls  atomic.Int32
}

func (s *statusT) run(context.Context, string, string, []byte) (Answer, error) {
	s.calls.Add(1)
	return Answer{Status: s.status, Body: []byte(`{"error":{"code":"busy"}}`), RetryAfter: 2}, nil
}
func (s *statusT) close(int, string) {}

// A node's own 429/503 (its slots and queue are full) goes to the next free node when nothing was sent; a sealed
// run, or a model only that node serves, gets the node's answer as before.
func TestNodeBusyTriesNextNode(t *testing.T) {
	setup := func(others ...*statusT) (*Manager, *statusT) {
		m := NewManager(Config{HubName: "hub", MaxInFlight: 2})
		full := &statusT{status: 429}
		for i, x := range append([]*statusT{full}, others...) {
			n := &Node{Name: string(rune('a' + i)), Source: SourceWebSocket, t: x}
			_, _, _ = m.attach(n, []protocol.Model{{ID: "m", State: "loaded"}})
			n.ewma["m"] = float64(10 * (i + 1)) // a first
		}
		return m, full
	}
	for _, st := range []int{429, 503} {
		m, full := setup(&statusT{status: 200})
		full.status = st
		r, err := m.Run(context.Background(), "m", "text/plain", []byte("x"))
		if err != nil || r.Status != 200 || r.Node != "b" || full.calls.Load() != 1 {
			t.Fatalf("%d: got %v %+v (calls on a: %d), want b's 200", st, err, r, full.calls.Load())
		}
	}
	m, full := setup()
	if r, err := m.Run(context.Background(), "m", "text/plain", []byte("x")); err != nil || r.Status != 429 || r.Node != "a" || r.RetryAfter != 2 {
		t.Fatalf("one node: got %v %+v, want its 429", err, r)
	}
	other := &statusT{status: 200}
	m, full = setup(other)
	if r, err := m.Run(context.Background(), "m", sealing.ContentType, []byte("x")); err != nil || r.Status != 429 || r.Node != "a" || other.calls.Load() != 0 {
		t.Fatalf("sealed: got %v %+v (calls on b: %d), want a's 429 and no retry", err, r, other.calls.Load())
	}
	if full.calls.Load() != 1 {
		t.Fatalf("sealed run sent %d times to a", full.calls.Load())
	}
}
