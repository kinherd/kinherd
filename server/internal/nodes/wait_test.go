// SPDX-License-Identifier: Apache-2.0

package nodes

import (
	"context"
	"errors"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/protocol"
)

// A request waits for a slot and the only node with its model drops: 503 (try again) at once, not 404 (no such
// model), also while a node without the model is full.
func TestWaitingRequestWhenNodeDrops(t *testing.T) {
	m := NewManager(Config{HubName: "hub", MaxInFlight: 1, QueueWait: 5 * time.Second})
	a := &Node{Name: "a", Source: SourceWebSocket, t: &answerT{d: time.Second}}
	b := &Node{Name: "b", Source: SourceWebSocket, t: &answerT{}, inflight: 1}
	_, _, _ = m.attach(a, []protocol.Model{{ID: "m", State: "loaded"}})
	_, _, _ = m.attach(b, []protocol.Model{{ID: "other", State: "loaded"}})
	running := startRun(context.Background(), m, nil)
	waitFor(t, "the running request", func() bool { return m.Snapshot()[0].InFlight == 1 })
	waiting := startRun(context.Background(), m, nil)
	time.Sleep(50 * time.Millisecond)
	start := time.Now()
	m.detach(a)
	o := <-waiting
	var re *RunError
	if !errors.As(o.err, &re) || re.Code != apierr.Unavailable || re.RetryAfter != 5 {
		t.Errorf("the waiting request got %v, want 503 unavailable with Retry-After 5", o.err)
	}
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Errorf("the waiting request was answered %v after the drop, want at once", d)
	}
	<-running
}

// A key that may use no node gets 404 at once, also while others wait for the model.
func TestNoCandidateDoesNotWait(t *testing.T) {
	m := NewManager(Config{HubName: "hub", MaxInFlight: 1, QueueWait: 5 * time.Second})
	x := &answerT{d: 500 * time.Millisecond}
	_, _, _ = m.attach(&Node{Name: "a", Source: SourceWebSocket, t: x}, []protocol.Model{{ID: "m", State: "loaded"}})
	first, second := startRun(context.Background(), m, nil), startRun(context.Background(), m, nil)
	waitFor(t, "a running request", func() bool { return x.calls.Load() == 1 })
	start := time.Now()
	_, err := m.RunSelect(context.Background(), "m", "x", nil, func([]Candidate) []string { return nil })
	if d := time.Since(start); !isCode(err, apierr.ModelNotFound) || d > 200*time.Millisecond {
		t.Errorf("got %v after %v, want model_not_found at once", err, d)
	}
	<-first
	<-second
}

// No slot is lost when requests are cancelled or time out while they wait for one.
func TestNoSlotLostOnCancel(t *testing.T) {
	m := NewManager(Config{HubName: "hub", MaxInFlight: 2, QueueWait: 3 * time.Millisecond})
	for _, name := range []string{"a", "b"} {
		_, _, _ = m.attach(&Node{Name: name, Source: SourceWebSocket, t: &answerT{d: time.Millisecond}}, []protocol.Model{{ID: "m"}})
	}
	done := make(chan struct{})
	for g := range 24 {
		go func() {
			for i := range 100 {
				ctx, cancel := context.WithTimeout(context.Background(), time.Duration((g*37+i*101)%5000)*time.Microsecond)
				_, _ = m.Run(ctx, "m", "x", nil)
				cancel()
			}
			done <- struct{}{}
		}()
	}
	for range 24 {
		<-done
	}
	for _, n := range m.Snapshot() {
		if n.InFlight != 0 {
			t.Errorf("node %s: %d slots still taken", n.Name, n.InFlight)
		}
	}
}
