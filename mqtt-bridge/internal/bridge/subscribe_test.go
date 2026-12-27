// SPDX-License-Identifier: Apache-2.0

package bridge

import (
	"bytes"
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
