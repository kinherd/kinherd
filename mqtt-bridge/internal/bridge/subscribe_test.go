// SPDX-License-Identifier: Apache-2.0

package bridge

import (
	"bytes"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	mqtt "github.com/mochi-mqtt/server/v2"
	"github.com/mochi-mqtt/server/v2/packets"
)

// denyRead is a broker ACL that refuses subscriptions to one topic while deny is set.
type denyRead struct {
	mqtt.HookBase
	topic string
	deny  atomic.Bool
}

func (h *denyRead) ID() string { return "deny-read" }
func (h *denyRead) Provides(b byte) bool {
	return bytes.Contains([]byte{mqtt.OnConnectAuthenticate, mqtt.OnACLCheck}, []byte{b})
}
func (h *denyRead) OnConnectAuthenticate(*mqtt.Client, packets.Packet) bool { return true }
func (h *denyRead) OnACLCheck(_ *mqtt.Client, topic string, write bool) bool {
	return write || topic != h.topic || !h.deny.Load()
}

// One refused subscription (an ACL without homeassistant/status) must not keep the bridge offline: it
// publishes online and announces for what works, reports unhealthy, and subscribes again until it is granted.
func TestSubscriptionRefused(t *testing.T) {
	h := &denyRead{topic: "homeassistant/status"}
	h.deny.Store(true)
	e := newEnv(t, opts{hook: h, tweak: func(b *Bridge) { b.subRetry = 50 * time.Millisecond }})
	if s := e.retained("aigw/bridge/status"); string(s) != "online" {
		t.Fatalf("status %q, want online for the subscriptions that work", s)
	}
	if e.retained("homeassistant/sensor/aigw/model_bird/config") == nil {
		t.Fatal("not announced")
	}
	if e.b.up.Load() {
		t.Fatal("healthy with a refused subscription")
	}
	e.publish("aigw/request/bird", jpeg)
	if r := decode(t, e.next("aigw/result/bird/").payload); !r.OK {
		t.Fatalf("requests still work: %+v", r.Error)
	}
	h.deny.Store(false) // the ACL is fixed: the retry subscribes and health recovers
	for deadline := time.Now().Add(5 * time.Second); !e.b.up.Load(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("not healthy after the ACL allows the topic")
		}
	}
	e.drain()
	e.publish("homeassistant/status", []byte("online"))
	e.next("homeassistant/sensor/")
}

// A connection's onUp that finishes after a newer connection's onUp must not change the health state.
func TestStaleOnUpKeepsState(t *testing.T) {
	h := &denyRead{topic: "homeassistant/status"}
	var block atomic.Bool
	entered, release := make(chan struct{}), make(chan struct{})
	e := newEnv(t, opts{hook: h, tweak: func(b *Bridge) {
		b.subRetry = time.Hour
		b.afterSubscribe = func() {
			if block.CompareAndSwap(true, false) {
				close(entered)
				<-release
			}
		}
	}})
	kick := func() {
		cl, ok := e.broker.Clients.Get("kinherd-mqtt-bridge")
		if !ok {
			t.Fatal("bridge client not connected")
		}
		cl.Stop(errors.New("test"))
	}
	waitUp := func(want bool) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); e.b.up.Load() != want; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("up = %v, want %v", !want, want)
			}
		}
	}
	waitUp(true)

	h.deny.Store(true)
	block.Store(true)
	kick() // this connection's subscription is refused, and its onUp stops before setting the state
	<-entered
	h.deny.Store(false)
	kick() // the next connection subscribes fully
	waitUp(true)

	close(release) // the stale onUp finishes now
	time.Sleep(300 * time.Millisecond)
	if !e.b.up.Load() || e.b.subFailed.Load() {
		t.Fatalf("stale onUp changed the state: up=%v subFailed=%v", e.b.up.Load(), e.b.subFailed.Load())
	}
}
