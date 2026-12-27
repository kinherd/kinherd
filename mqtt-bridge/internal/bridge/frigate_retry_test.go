// SPDX-License-Identifier: Apache-2.0

package bridge

import (
	"bytes"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
)

// A failed Frigate run is tried again on the event's next update, at most frigateAttempts times in all.
func TestFrigateFailedEventRetried(t *testing.T) {
	var failFlaky atomic.Bool
	failFlaky.Store(true)
	e := newEnv(t, opts{hub: func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if bytes.HasSuffix(body, []byte("bad")) || bytes.HasSuffix(body, []byte("flaky")) && failFlaky.Load() {
			w.WriteHeader(404) // not retried by the hub client: one hub call per run
			_, _ = w.Write([]byte(`{"error":{"code":"model_not_found","message":"no node"}}`))
			return
		}
		classifyOK(t, nil)(w, r)
	}})
	for _, id := range []string{"flaky", "bad", "z"} {
		e.fetches[id] = new(atomic.Int32)
	}

	// A hiccup: the first run fails, the next update runs it again and succeeds.
	e.publish("frigate/events", frigateMsg("new", "flaky", "garden", "bird", 0.9))
	if r := decode(t, e.next("aigw/result/bird/flaky").payload); r.OK {
		t.Fatal("first run should fail")
	}
	failFlaky.Store(false)
	e.publish("frigate/events", frigateMsg("update", "flaky", "garden", "bird", 0.9))
	if r := decode(t, e.next("aigw/result/bird/flaky").payload); !r.OK {
		t.Fatalf("update after a failure not retried: %+v", r.Error)
	}
	e.publish("frigate/events", frigateMsg("update", "flaky", "garden", "bird", 0.9)) // done: ignored

	// A lasting failure: three runs, then the event's updates are ignored.
	for range frigateAttempts {
		e.publish("frigate/events", frigateMsg("update", "bad", "garden", "bird", 0.9))
		if r := decode(t, e.next("aigw/result/bird/bad").payload); r.OK {
			t.Fatal("bad should fail")
		}
	}
	e.publish("frigate/events", frigateMsg("update", "bad", "garden", "bird", 0.9))
	e.publish("frigate/events", frigateMsg("new", "z", "garden", "bird", 0.9))
	if m := e.next("aigw/result/bird/"); m.topic != "aigw/result/bird/z" {
		t.Fatalf("got %s, want z: a done or exhausted event must not run again", m.topic)
	}
	if n := e.fetches["bad"].Load(); n != frigateAttempts {
		t.Fatalf("bad fetched %d times, want %d", n, frigateAttempts)
	}
}
