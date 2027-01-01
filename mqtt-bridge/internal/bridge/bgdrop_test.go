// SPDX-License-Identifier: Apache-2.0

package bridge

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// Background publishes still queued when Run returns are dropped; the log says how many.
func TestShutdownLogsDroppedBackgroundPublishes(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close() // no broker: the final offline publish waits until stopGrace is over
	kf := filepath.Join(t.TempDir(), "hub.key")
	if err := os.WriteFile(kf, []byte(testKey), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := ParseConfig([]byte(fmt.Sprintf(`
hub: {url: 'http://127.0.0.1:1', keyFile: %s, retries: 0}
mqtt: {url: 'mqtt://%s'}
models: [bird]
health: {listen: 'off'}
`, kf, addr)))
	if err != nil {
		t.Fatal(err)
	}
	var logs syncBuf
	b, err := New(cfg, "test", slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	b.stopGrace = 100 * time.Millisecond
	entered, hold := make(chan struct{}), make(chan struct{})
	defer close(hold)
	b.offload(func() { close(entered); <-hold }) // keeps the background publisher busy
	for range 3 {
		b.offload(func() { t.Error("ran a queued publish after shutdown") })
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = b.Run(ctx, time.Second); close(done) }()
	<-entered
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return")
	}
	if s := logs.String(); !strings.Contains(s, "dropping queued background publishes") || !strings.Contains(s, "count=3") {
		t.Fatalf("no log with the dropped count:\n%s", s)
	}
}
