// SPDX-License-Identifier: Apache-2.0

package nodes

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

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

// streamThenBusy streams one chunk to the caller, then answers 429.
type streamThenBusy struct{ calls atomic.Int32 }

func (s *streamThenBusy) run(ctx context.Context, _, _ string, _ []byte) (Answer, error) {
	s.calls.Add(1)
	if fn := streamOf(ctx); fn != nil {
		if err := fn(StreamChunk{Data: []byte(`{"delta":"hi"}`)}); err != nil {
			return Answer{}, err
		}
	}
	return Answer{Status: 429, Body: []byte(`{"error":{"code":"busy"}}`)}, nil
}
func (s *streamThenBusy) close(int, string) {}

// Once a chunk went to the caller, a later 429/503 from that node is final: the run never starts over on another
// node (the caller would get two answers spliced together).
func TestNodeBusyAfterChunkNotRetried(t *testing.T) {
	m := NewManager(Config{HubName: "hub", MaxInFlight: 2})
	first, other := &streamThenBusy{}, &statusT{status: 200}
	for i, x := range []transport{first, other} {
		n := &Node{Name: string(rune('a' + i)), Source: SourceWebSocket, t: x}
		_, _, _ = m.attach(n, []protocol.Model{{ID: "m", State: "loaded"}})
		n.ewma["m"] = float64(10 * (i + 1)) // a first
	}
	var got atomic.Int32
	ctx := WithStream(context.Background(), func(StreamChunk) error { got.Add(1); return nil })
	r, err := m.Run(ctx, "m", "text/plain", []byte("x"))
	if err != nil || r.Status != 429 || r.Node != "a" {
		t.Fatalf("got %v %+v, want a's 429", err, r)
	}
	if first.calls.Load() != 1 || other.calls.Load() != 0 || got.Load() != 1 {
		t.Fatalf("calls a=%d b=%d chunks=%d, want 1, 0, 1", first.calls.Load(), other.calls.Load(), got.Load())
	}
}

// When the other node has no free slot, the caller gets the busy node's answer at once, not after QueueWait.
func TestNodeBusyOtherFullNoWait(t *testing.T) {
	m := NewManager(Config{HubName: "hub", MaxInFlight: 2, QueueWait: 5 * time.Second})
	full, other := &statusT{status: 429}, &statusT{status: 200}
	var b *Node
	for i, x := range []*statusT{full, other} {
		n := &Node{Name: string(rune('a' + i)), Source: SourceWebSocket, t: x}
		_, _, _ = m.attach(n, []protocol.Model{{ID: "m", State: "loaded"}})
		n.ewma["m"] = float64(10 * (i + 1)) // a first
		b = n
	}
	m.mu.Lock()
	b.inflight = 2 // b is at MaxInFlight
	m.mu.Unlock()
	start := time.Now()
	r, err := m.Run(context.Background(), "m", "text/plain", []byte("x"))
	if err != nil || r.Status != 429 || r.Node != "a" || other.calls.Load() != 0 {
		t.Fatalf("got %v %+v (calls on b: %d), want a's 429", err, r, other.calls.Load())
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("waited %v for a full node, want the 429 at once", d)
	}
}
