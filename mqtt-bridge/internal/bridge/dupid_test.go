// SPDX-License-Identifier: Apache-2.0

package bridge

import (
	"bytes"
	"encoding/base64"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/paho"
)

func imgReq(id string, img []byte) []byte {
	return []byte(`{"id":"` + id + `","image":"` + base64.StdEncoding.EncodeToString(img) + `"}`)
}

// A retry with the same id after a failed run gets the first answer again, on the result topic and on the
// retry's own MQTT v5 response topic with its own correlation data; the model is not run again.
func TestRetrySameIDAfterHubFailure(t *testing.T) {
	e := newEnv(t, opts{hub: func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(503)
		_, _ = w.Write([]byte(`{"error":{"code":"unavailable","message":"node offline"}}`))
	}})
	e.publish("aigw/request/bird", imgReq("f1", jpeg))
	first := e.next("aigw/result/bird/f1").payload
	if r := decode(t, first); r.OK || r.Error.Code != "unavailable" {
		t.Fatalf("first %s", first)
	}
	hits := e.hubHits.Load() // 2: retries 1

	e.publish("aigw/request/bird", imgReq("f1", jpeg))
	if again := e.next("aigw/result/bird/f1").payload; !bytes.Equal(again, first) {
		t.Fatalf("retry got %s, want the stored answer %s", again, first)
	}
	e.b.onRequest(&paho.Publish{Topic: "aigw/request/bird", Payload: imgReq("f1", jpeg),
		Properties: &paho.PublishProperties{ResponseTopic: "aigw/response/me", CorrelationData: []byte("c2")}})
	m := e.next("aigw/response/me")
	if !bytes.Equal(m.payload, first) || string(m.corr) != "c2" {
		t.Fatalf("response %s corr %q", m.payload, m.corr)
	}
	if n := e.hubHits.Load(); n != hits {
		t.Fatalf("hub hits %d after the retries, want %d (no second run)", n, hits)
	}
}

// silent fails if a message on prefix arrives within d.
func (e *env) silent(prefix string, d time.Duration) {
	e.t.Helper()
	for _, m := range e.pending {
		if strings.HasPrefix(m.topic, prefix) {
			e.t.Fatalf("unexpected %s: %s", m.topic, m.payload)
		}
	}
	deadline := time.After(d)
	for {
		select {
		case m := <-e.msgs:
			if strings.HasPrefix(m.topic, prefix) {
				e.t.Fatalf("unexpected %s: %s", m.topic, m.payload)
			}
			e.pending = append(e.pending, m)
		case <-deadline:
			return
		}
	}
}

// A duplicate without a response topic must not put a 409 on the shared result topic: whoever waits there for
// the first request would take it as that request's answer, and with a different payload anyone allowed to
// publish could put an error under someone else's id. Only a kept answer is published again.
func TestDuplicateWhileRunning(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	e := newEnv(t, opts{hub: func(w http.ResponseWriter, r *http.Request) {
		<-release
		classifyOK(t, nil)(w, r)
	}})
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	e.publish("aigw/request/bird", imgReq("r1", jpeg))
	for deadline := time.Now().Add(5 * time.Second); e.hubHits.Load() == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("hub not called")
		}
	}
	e.publish("aigw/request/bird", imgReq("r1", jpeg))
	e.publish("aigw/request/bird", imgReq("r1", append(jpeg, 'z')))
	e.silent("aigw/result/bird/r1", 300*time.Millisecond)
	// with a response topic the 409 goes there, and only there
	e.b.onRequest(&paho.Publish{Topic: "aigw/request/bird", Payload: imgReq("r1", jpeg),
		Properties: &paho.PublishProperties{ResponseTopic: "aigw/response/me", CorrelationData: []byte("c1")}})
	m := e.next("aigw/response/me")
	if r := decode(t, m.payload); r.OK || r.Error.Status != 409 || r.Error.Code != "duplicate_request_running" || string(m.corr) != "c1" {
		t.Fatalf("duplicate with a response topic: %+v corr %q", r, m.corr)
	}
	e.silent("aigw/result/bird/r1", 100*time.Millisecond)

	once.Do(func() { close(release) })
	done := e.next("aigw/result/bird/r1").payload
	if r := decode(t, done); !r.OK {
		t.Fatalf("the first request's result is not the run's answer: %s", done)
	}
	e.publish("aigw/request/bird", imgReq("r1", jpeg))
	if again := e.next("aigw/result/bird/r1").payload; !bytes.Equal(again, done) {
		t.Fatalf("after the run: %s, want %s", again, done)
	}
	e.publish("aigw/request/bird", imgReq("r1", append(jpeg, 'x')))
	e.silent("aigw/result/bird/r1", 300*time.Millisecond)
	e.b.onRequest(&paho.Publish{Topic: "aigw/request/bird", Payload: imgReq("r1", append(jpeg, 'x')),
		Properties: &paho.PublishProperties{ResponseTopic: "aigw/response/me", CorrelationData: []byte("c2")}})
	if r := decode(t, e.next("aigw/response/me").payload); r.Error == nil || r.Error.Code != "duplicate_request_mismatch" || r.Error.Status != 409 {
		t.Fatalf("other request with the same id: %+v", r)
	}
	if n := e.hubHits.Load(); n != 1 {
		t.Fatalf("hub hits %d, want 1", n)
	}
}

func TestConstantCorrelationData(t *testing.T) {
	e := newEnv(t, opts{})
	for _, img := range [][]byte{jpeg, append(jpeg, 'y')} {
		e.b.onRequest(&paho.Publish{Topic: "aigw/request/bird", Payload: img,
			Properties: &paho.PublishProperties{ResponseTopic: "aigw/response/cam", CorrelationData: []byte("1")}})
		m := e.next("aigw/response/cam")
		if r := decode(t, m.payload); !r.OK || r.ID != "1" || string(m.corr) != "1" {
			t.Fatalf("response %s corr %q", m.payload, m.corr)
		}
	}
	if n := e.hubHits.Load(); n != 2 {
		t.Fatalf("hub hits %d, want 2", n)
	}
}

// A job that failed before the hub was called (here: the snapshot is missing) did not run the model, so a
// retry with the same id runs.
func TestRetrySameIDAfterFailureBeforeHub(t *testing.T) {
	e := newEnv(t, opts{})
	e.fetches["missing"] = new(atomic.Int32)
	u := e.b.cfg.Frigate.URL + "/api/events/missing/snapshot.jpg?crop=1"
	for range 2 {
		e.publish("aigw/request/bird", []byte(`{"id":"m1","url":"`+u+`"}`))
		if r := decode(t, e.next("aigw/result/bird/m1").payload); r.OK || r.Error.Code != "image_not_found" {
			t.Fatalf("result %+v", r.Error)
		}
	}
	if n := e.fetches["missing"].Load(); n != 2 {
		t.Fatalf("fetched %d times, want 2", n)
	}
}
