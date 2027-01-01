// SPDX-License-Identifier: Apache-2.0

package bridge

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// newIdle builds a bridge without running it (no broker: results fail fast with "not connected").
func newIdle(t *testing.T, hubURL, extra string) *Bridge {
	t.Helper()
	kf := filepath.Join(t.TempDir(), "hub.key")
	if err := os.WriteFile(kf, []byte(testKey), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := ParseConfig([]byte(fmt.Sprintf("hub: {url: %s, keyFile: %s, retries: 2, timeoutSec: 1}\nmqtt: {url: 'mqtt://127.0.0.1:1'}\nmodels: [bird]\n%s\n", hubURL, kf, extra)))
	if err != nil {
		t.Fatal(err)
	}
	b, err := New(cfg, "test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	b.hub.sleep = func(context.Context, time.Duration) error { return nil } // no backoff: only the limiter spaces calls
	return b
}

func (b *Bridge) testJob() *job {
	return &job{id: "r", model: "bird", source: "request", image: jpeg, entity: b.modelEntity("bird"), enqueued: time.Now()}
}

// Every hub call, retries included, takes a slot from limits.ratePerMinute.
func TestRetriesTakeRateLimitSlots(t *testing.T) {
	var hits atomic.Int32
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(503)
	}))
	defer hub.Close()
	b := newIdle(t, hub.URL, "limits: {ratePerMinute: 300}") // one call per 200 ms
	b.lim.next = time.Now()                                  // no burst credit
	start := time.Now()
	b.process(context.Background(), b.testJob())
	if n := hits.Load(); n != 3 {
		t.Fatalf("hub called %d times, want 3 (retries: 2)", n)
	}
	if d := time.Since(start); d < 350*time.Millisecond {
		t.Fatalf("3 calls in %v: the retries skipped the rate limiter (want >= 400 ms at 300/min)", d)
	}
}

// A run that timed out may still be running on the node: it is not sent again.
func TestHubTimeoutNotRetried(t *testing.T) {
	var hits atomic.Int32
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body) // once the body is read, the server notices that the client has gone
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer hub.Close()
	b := newIdle(t, hub.URL, "limits: {ratePerMinute: -1}")
	_, err := b.hub.Run(context.Background(), "bird", jpeg)
	if ae := asAPIError(err); ae.Code != "hub_timeout" {
		t.Fatalf("err %v", err)
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("hub called %d times after a timeout, want 1", n)
	}
}
