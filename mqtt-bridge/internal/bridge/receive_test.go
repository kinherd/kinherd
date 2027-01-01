// SPDX-License-Identifier: Apache-2.0

package bridge

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/paho"
)

// offlineBridge is a bridge, not running yet, whose broker never answers (nothing listens on its port), so every
// publish waits for a connection until its context ends.
func offlineBridge(t *testing.T, hub http.HandlerFunc, limits string) *Bridge {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	srv := httptest.NewServer(hub)
	t.Cleanup(srv.Close)
	frigate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(jpeg) }))
	t.Cleanup(frigate.Close)
	kf := filepath.Join(t.TempDir(), "hub.key")
	if err := os.WriteFile(kf, []byte(testKey), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := ParseConfig([]byte(fmt.Sprintf(`
hub: {url: %s, keyFile: %s, retries: 0}
mqtt: {url: 'mqtt://%s'}
models: [bird]
limits: {ratePerMinute: -1, %s}
frigate: {url: %s, rules: [{name: any, model: bird}]}
health: {listen: 'off'}
logLevel: error
`, srv.URL, kf, addr, limits, frigate.URL)))
	if err != nil {
		t.Fatal(err)
	}
	b, err := New(cfg, "test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// newOffline runs an offlineBridge with one worker and room for one job: the case where a blocking receive path
// would show.
func newOffline(t *testing.T, hub http.HandlerFunc) *Bridge {
	t.Helper()
	b := offlineBridge(t, hub, "workers: 1, queueSize: 1")
	b.stopGrace = 100 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = b.Run(ctx, 100*time.Millisecond); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	deadline := time.Now().Add(5 * time.Second)
	for b.cm.Load() == nil {
		if time.Now().After(deadline) {
			t.Fatal("no connection manager")
		}
		time.Sleep(10 * time.Millisecond)
	}
	return b
}

// The MQTT client delivers every message through one callback goroutine: a refusal or a discovery
// announce must not wait for broker acknowledgements there.
func TestReceivePathDoesNotBlock(t *testing.T) {
	b := newOffline(t, classifyOK(t, nil))
	for _, c := range []struct {
		name string
		p    *paho.Publish
	}{
		{"refused request", &paho.Publish{Topic: "aigw/request/secret", Payload: jpeg}},
		{"bad json", &paho.Publish{Topic: "aigw/request/bird", Payload: []byte(`{"id":"x"`)}},
		{"new camera", &paho.Publish{Topic: "frigate/events", Payload: frigateMsg("new", "e1", "porch", "cat", 0.9)}},
	} {
		done := make(chan struct{})
		go func() { b.onMessage(c.p); close(done) }()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("%s: the receive callback blocked", c.name)
		}
	}
}

func TestReceiveMaximumSet(t *testing.T) {
	cfg := &Config{}
	cfg.defaults()
	cfg.MQTT.URL = "mqtt://127.0.0.1:1883"
	cfg.Limits.QueueSize, cfg.Limits.Workers = 40, 3
	b := &Bridge{cfg: cfg}
	mc, err := b.mqttConfig()
	if err != nil {
		t.Fatal(err)
	}
	p, err := mc.ConnectPacketBuilder(&paho.Connect{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if p.Properties.ReceiveMaximum == nil || *p.Properties.ReceiveMaximum != 43 {
		t.Fatalf("ReceiveMaximum = %v, want queueSize+workers (43)", p.Properties.ReceiveMaximum)
	}
}

// A flood of busy refusals or Home Assistant birth messages must not start a goroutine per message while the
// broker is slow (each would wait up to 10–15 s for acknowledgements).
func TestFloodGoroutinesBounded(t *testing.T) {
	var hits atomic.Int32
	release := make(chan struct{})
	b := newOffline(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	t.Cleanup(func() { close(release) })
	b.onMessage(&paho.Publish{Topic: "aigw/request/bird", Payload: jpeg}) // the worker takes it and waits on the hub
	for deadline := time.Now().Add(5 * time.Second); hits.Load() == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("hub not called")
		}
	}
	b.onMessage(&paho.Publish{Topic: "aigw/request/bird", Payload: jpeg}) // fills the queue (queueSize 1)
	before := runtime.NumGoroutine()
	for range 200 {
		b.onMessage(&paho.Publish{Topic: "aigw/request/bird", Payload: jpeg}) // busy
	}
	for range 200 {
		b.onMessage(&paho.Publish{Topic: "homeassistant/status", Payload: []byte("online")})
	}
	time.Sleep(100 * time.Millisecond)
	if n := runtime.NumGoroutine() - before; n > 20 {
		t.Fatalf("%d goroutines started for 400 messages", n)
	}
}
