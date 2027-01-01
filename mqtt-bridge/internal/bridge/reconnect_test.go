// SPDX-License-Identifier: Apache-2.0

package bridge

import (
	"context"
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

// Two bridges with one client id end each other's connection. They must not do that in a tight loop, and the log
// must name the cause.
func TestSameClientIDSlowsDown(t *testing.T) {
	t.Parallel()
	var logs [2]syncBuf
	e := newEnv(t, opts{tweak: func(b *Bridge) {
		b.log, b.stopGrace = slog.New(slog.NewTextHandler(&logs[0], nil)), 100*time.Millisecond
	}})
	b2, err := New(e.b.cfg, "second", slog.New(slog.NewTextHandler(&logs[1], nil)))
	if err != nil {
		t.Fatal(err)
	}
	b2.stopGrace = 100 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = b2.Run(ctx, time.Second); close(done) }()
	defer func() { cancel(); <-done }()
	time.Sleep(3 * time.Second)
	a, b := logs[0].String(), logs[1].String()
	if n := strings.Count(a+b, "mqtt connected"); n < 3 || n > 5 { // both, then one per pause of 2 s
		t.Errorf("%d connections in 3 s, want 3 to 5", n)
	}
	if !strings.Contains(a, "same mqtt.clientId") || !strings.Contains(a, "clientId="+e.b.cfg.MQTT.ClientID) {
		t.Errorf("the log does not name the client id:\n%.2000s", a)
	}
}

func TestReconnectDelay(t *testing.T) {
	b := &Bridge{}
	expect := func(what string, attempt int, want time.Duration) {
		t.Helper()
		if d := b.reconnectDelay(attempt); d != want {
			t.Errorf("%s: wait %v, want %v", what, d, want)
		}
	}
	expect("first connection", 0, 0)
	expect("broker away", 1, 2*time.Second)
	expect("broker away for long", 50, 2*time.Second)
	b.connectedAt = time.Now()
	for _, s := range []time.Duration{2, 4, 8, 16, 32, 60, 60} {
		expect("short connection", 0, s*time.Second)
	}
	expect("failed attempt after a short connection", 1, 2*time.Second)
	b.connectedAt = time.Now().Add(-31 * time.Second)
	expect("long connection", 0, 0)
	b.connectedAt = time.Now()
	expect("short again", 0, 2*time.Second)
}
