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

// oneAtATime serves one run at a time, as a phone does: a second run waits for the first.
type oneAtATime struct {
	mu    sync.Mutex
	d     time.Duration
	calls atomic.Int32
}

func (o *oneAtATime) run(context.Context, string, string, []byte) (Answer, error) {
	o.calls.Add(1)
	o.mu.Lock()
	defer o.mu.Unlock()
	time.Sleep(o.d)
	return Answer{Status: 200, Body: []byte(`{}`)}, nil
}
func (o *oneAtATime) close(int, string) {}

// A second request goes to an idle node rather than queuing behind the first on a busy, slightly faster one; a
// far slower idle node is not preferred.
func TestIdleNodeBeforeBusyFaster(t *testing.T) {
	for _, tc := range []struct {
		name     string
		slowEWMA float64
		want     string
	}{{"similar", 150, "b"}, {"far slower", 1000, "a"}} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewManager(Config{HubName: "hub", MaxInFlight: 2})
			ta, tb := &oneAtATime{d: 200 * time.Millisecond}, &oneAtATime{d: 200 * time.Millisecond}
			for _, x := range []struct {
				name string
				t    transport
				ewma float64
			}{{"a", ta, 100}, {"b", tb, tc.slowEWMA}} {
				n := &Node{Name: x.name, Source: SourceWebSocket, t: x.t}
				_, _, _ = m.attach(n, []protocol.Model{{ID: "m", State: "loaded"}})
				n.ewma["m"] = x.ewma
			}
			first := make(chan struct{})
			go func() {
				defer close(first)
				_, _ = m.Run(context.Background(), "m", "text/plain", []byte("1"))
			}()
			waitFor(t, "first run on a", func() bool { return ta.calls.Load() == 1 })
			if c := m.Candidates("m"); c[0].Name != tc.want {
				t.Fatalf("candidates %+v, want %s first", c, tc.want)
			}
			start := time.Now()
			r, err := m.Run(context.Background(), "m", "text/plain", []byte("2"))
			wait := time.Since(start)
			<-first
			if err != nil || r.Node != tc.want {
				t.Fatalf("second request on %q (%v), want %s", r.Node, err, tc.want)
			}
			t.Logf("second request on %s answered after %v", r.Node, wait)
		})
	}
}
