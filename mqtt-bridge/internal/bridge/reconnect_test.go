// SPDX-License-Identifier: Apache-2.0

package bridge

import (
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// A request stored on the broker (published with the retain flag) runs once, not again at every reconnect.
func TestRetainedRequestRunsOnce(t *testing.T) {
	t.Parallel()
	var logs syncBuf
	e := newEnv(t, opts{tweak: func(b *Bridge) { b.log = slog.New(slog.NewTextHandler(&logs, nil)) }})
	if err := e.broker.Publish("aigw/request/bird", jpeg, true, 1); err != nil {
		t.Fatal(err)
	}
	if r := decode(t, e.next("aigw/result/bird/").payload); !r.OK {
		t.Fatalf("live request with the retain flag: %+v", r.Error)
	}
	if e.retained("aigw/request/bird") == nil {
		t.Fatal("the broker stored no request, so this test shows nothing")
	}
	for id, cl := range e.broker.Clients.GetAll() {
		if id == e.b.cfg.MQTT.ClientID {
			cl.Stop(errors.New("test"))
		}
	}
	for deadline := time.Now().Add(10 * time.Second); strings.Count(logs.String(), "mqtt connected") < 2 || !e.b.up.Load(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("no reconnect:\n%s", logs.String())
		}
	}
	// a stored message comes right after the subscription; a new request answered after it proves there was none
	e.publish("aigw/request/clip", jpeg)
	e.next("aigw/result/clip/")
	if n := e.hubHits.Load(); n != 2 {
		t.Fatalf("hub called %d times, want 2 (the retained request ran again)", n)
	}
}
