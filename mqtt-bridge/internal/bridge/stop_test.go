// SPDX-License-Identifier: Apache-2.0

package bridge

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	mqtt "github.com/mochi-mqtt/server/v2"
	"github.com/mochi-mqtt/server/v2/packets"
)

// Without a broker nothing can be delivered, so a stop takes the drain and one grace period at most, however many
// jobs are left. The defaults are 20 s + 3 s; Compose kills the container after 25 s.
func TestStopWithoutBroker(t *testing.T) {
	t.Parallel()
	hangs := func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}
	for _, c := range []struct {
		name        string
		hub         http.HandlerFunc
		jobs        int
		grace       time.Duration
		publishWait time.Duration
	}{
		{"full queue and hub answers", classifyOK(t, nil), 18, 300 * time.Millisecond, 0},
		{"full queue and hub hangs", hangs, 18, 300 * time.Millisecond, 0},
		// the job gives up on the broker within the grace period: the last message gets the rest of it, not a new one
		{"one job ends after the drain", classifyOK(t, nil), 1, 2 * time.Second, 1500 * time.Millisecond},
		{"no job", classifyOK(t, nil), 0, 300 * time.Millisecond, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			const drain = 500 * time.Millisecond
			b := offlineBridge(t, c.hub, "workers: 2, queueSize: 16")
			b.stopGrace, b.publishWait = c.grace, c.publishWait
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { _ = b.Run(ctx, drain); close(done) }()
			for range c.jobs {
				b.jobs <- b.testJob() // the last two are accepted once the workers have taken two
			}
			start := time.Now()
			cancel()
			<-done
			if d, limit := time.Since(start), drain+c.grace; d > limit+500*time.Millisecond {
				t.Fatalf("stopped after %v, want about %v at most", d, limit)
			}
		})
	}
}

// stalled is a broker that takes its time for each message under a topic prefix.
type stalled struct {
	mqtt.HookBase
	prefix []byte
	delay  time.Duration
}

func (h *stalled) ID() string { return "stalled" }
func (h *stalled) Provides(b byte) bool {
	return bytes.Contains([]byte{mqtt.OnConnectAuthenticate, mqtt.OnACLCheck}, []byte{b})
}
func (h *stalled) OnConnectAuthenticate(*mqtt.Client, packets.Packet) bool { return true }
func (h *stalled) OnACLCheck(_ *mqtt.Client, topic string, write bool) bool {
	if write && bytes.HasPrefix([]byte(topic), h.prefix) {
		time.Sleep(h.delay)
	}
	return true
}

// A connected broker that is too slow for the grace period still marks the bridge offline: a disconnect without
// the will would leave every entity available.
func TestStopWithSlowBroker(t *testing.T) {
	t.Parallel()
	h := &stalled{prefix: []byte("aigw/state/"), delay: time.Second}
	e := newEnv(t, opts{hook: h, tweak: func(b *Bridge) { b.stopGrace = 100 * time.Millisecond }, drain: 100 * time.Millisecond})
	e.publish("aigw/request/bird", jpeg)
	for deadline := time.Now().Add(5 * time.Second); e.hubHits.Load() == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the hub got no request")
		}
	}
	e.stop()
	for deadline := time.Now().Add(5 * time.Second); string(e.retained("aigw/bridge/status")) != "offline"; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("status %q after the stop, want offline", e.retained("aigw/bridge/status"))
		}
	}
}
