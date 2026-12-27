// SPDX-License-Identifier: Apache-2.0

package bridge

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"sync"
	"testing"
	"time"
)

// Someone sends another client's id first with a different payload. The real request is refused on the
// rejected topic with its own digest, the first requester's result topic gets only its own result, and every
// result names the digest of the payload it answers.
func TestSquattedIDIsReportedOnRejectedTopic(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	e := newEnv(t, opts{hub: func(w http.ResponseWriter, r *http.Request) {
		<-release
		classifyOK(t, nil)(w, r)
	}})
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	digest := func(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }
	squat, victim := imgReq("v1", append(jpeg, 's')), imgReq("v1", jpeg)

	e.publish("aigw/request/bird", squat)
	for deadline := time.Now().Add(5 * time.Second); e.hubHits.Load() == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("hub not called")
		}
	}
	e.publish("aigw/request/bird", victim) // while the squat runs
	m := e.next("aigw/rejected/bird/v1")
	r := decode(t, m.payload)
	if r.OK || r.Error.Code != "duplicate_request_mismatch" || r.PayloadSHA256 != digest(victim) {
		t.Fatalf("rejected %s, want mismatch with digest %s", m.payload, digest(victim))
	}
	e.silent("aigw/result/bird/v1", 200*time.Millisecond)

	once.Do(func() { close(release) })
	first := decode(t, e.next("aigw/result/bird/v1").payload)
	if !first.OK || first.PayloadSHA256 != digest(squat) {
		t.Fatalf("first result %+v, want ok with digest %s", first, digest(squat))
	}
	e.publish("aigw/request/bird", victim) // after the squat is done: still mismatch
	if r := decode(t, e.next("aigw/rejected/bird/v1").payload); r.Error == nil || r.Error.Code != "duplicate_request_mismatch" || r.PayloadSHA256 != digest(victim) {
		t.Fatalf("rejected after the run: %+v", r)
	}
	e.silent("aigw/result/bird/v1", 200*time.Millisecond)

	raw := append(jpeg, 'r') // a raw image request has a digest too
	e.publish("aigw/request/clip", raw)
	if r := decode(t, e.next("aigw/result/clip/").payload); !r.OK || r.PayloadSHA256 != digest(raw) {
		t.Fatalf("raw result %+v, want digest %s", r, digest(raw))
	}
}
