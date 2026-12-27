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
	"sync"
	"testing"
	"time"
)

// With hub.ownNodesOnly: false a run may go to another owner's priced node. The hub refuses to charge one key
// twice for one X-Request-ID (its credit hold is keyed on key and request id), so whether a request can be
// charged twice depends on the X-Request-ID the bridge sends:
//   - the retries of one job carry the same X-Request-ID: covered, checked below;
//   - the same client request run again as a new job (the bridge restarted, or the id is older than
//     limits.dedupeTTLMin or was pushed out by dedupeMax) gets a new X-Request-ID, so the hub charges it again.
//
// The second part is an open decision (hub idempotency store, a bridge-derived X-Request-ID, or neither), so it
// is an expected failure: the test skips while the gap exists and fails once it is closed, to drop the skip.
func TestMarketRunRequestIDAcrossJobs(t *testing.T) {
	var mu sync.Mutex
	var ids []string
	fail := true
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ids = append(ids, r.Header.Get("X-Request-ID"))
		f := fail
		mu.Unlock()
		if r.Header.Get("X-Max-Price") != "" {
			t.Errorf("X-Max-Price %q with ownNodesOnly: false", r.Header.Get("X-Max-Price"))
		}
		if f { // a gateway timeout after the node may have run: retried
			w.WriteHeader(504)
			return
		}
		fmt.Fprint(w, `{"model":{"id":"bird"},"output":{}}`)
	}))
	defer hub.Close()
	kf := filepath.Join(t.TempDir(), "hub.key")
	if err := os.WriteFile(kf, []byte(testKey), 0o600); err != nil {
		t.Fatal(err)
	}
	start := func() *Bridge { // a fresh bridge process: nothing remembered
		cfg, err := ParseConfig([]byte(fmt.Sprintf("hub: {url: %s, keyFile: %s, ownNodesOnly: false, retries: 2}\nmqtt: {url: 'mqtt://127.0.0.1:1'}\nmodels: [bird]\nlimits: {ratePerMinute: -1}\n", hub.URL, kf)))
		if err != nil {
			t.Fatal(err)
		}
		b, err := New(cfg, "test", slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		b.hub.sleep = func(context.Context, time.Duration) error { return nil }
		return b
	}
	job := func(b *Bridge) *job {
		return &job{id: "door-1", key: "req:bird:door-1", model: "bird", source: "request", image: jpeg,
			entity: b.modelEntity("bird"), enqueued: time.Now()}
	}

	b := start()
	b.process(context.Background(), job(b))
	mu.Lock()
	if len(ids) != 3 || ids[0] != ids[1] || ids[1] != ids[2] {
		t.Fatalf("retries of one job: X-Request-ID %q, want 3 equal ids", ids)
	}
	ids, fail = nil, false
	mu.Unlock()

	// The client sends door-1 again after a restart of the bridge: a second job, a second hub run.
	for range 2 {
		b := start()
		b.process(context.Background(), job(b))
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ids) != 2 {
		t.Fatalf("hub calls %d, want 2", len(ids))
	}
	if ids[0] != ids[1] {
		t.Skipf("expected failure, open decision on hub idempotency for market runs: one client request id run as two jobs "+
			"sends X-Request-ID %s then %s, so the hub's per-request credit hold sees a new request and can charge it again", ids[0], ids[1])
	}
	t.Fatal("the same client request now sends the same X-Request-ID: the gap is closed, remove the expected failure")
}
