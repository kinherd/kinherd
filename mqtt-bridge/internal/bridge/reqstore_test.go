// SPDX-License-Identifier: Apache-2.0

package bridge

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestReqStore(t *testing.T) {
	now := time.Unix(1e9, 0)
	s := newReqStore(time.Minute, 100, 100, 30)
	s.now = func() time.Time { return now }
	a, b := [32]byte{1}, [32]byte{2}
	if k, _ := s.begin("x", a); k != dupNew {
		t.Fatal("first")
	}
	if k, _ := s.begin("x", a); k != dupRunning {
		t.Fatal("running")
	}
	if k, _ := s.begin("x", b); k != dupMismatch {
		t.Fatal("mismatch")
	}
	s.finish("x", []byte("answer-x"))
	if k, ans := s.begin("x", a); k != dupDone || string(ans) != "answer-x" {
		t.Fatalf("done %v %q", k, ans)
	}
	// Too large for one answer: remembered without it.
	s.begin("big", a)
	s.finish("big", bytes.Repeat([]byte{'b'}, 31))
	if k, ans := s.begin("big", a); k != dupDone || ans != nil {
		t.Fatalf("big %v %q", k, ans)
	}
	// The total is capped: the oldest answers are dropped first.
	for _, k := range []string{"p", "q", "r", "s"} {
		s.begin(k, a)
		s.finish(k, bytes.Repeat([]byte{'z'}, 30))
	}
	if _, ans := s.begin("p", a); ans != nil {
		t.Fatal("oldest answer kept past the byte cap")
	}
	if _, ans := s.begin("s", a); ans == nil {
		t.Fatal("newest answer dropped")
	}
	if s.used > 100 {
		t.Fatalf("%d bytes stored, cap 100", s.used)
	}
	// TTL: an id that finished a minute ago is new again.
	now = now.Add(time.Minute)
	if k, _ := s.begin("s", b); k != dupNew {
		t.Fatal("expired id not new")
	}
	// Full of running ids: none is dropped (a dropped one could run twice).
	r := newReqStore(time.Minute, 2, 100, 30)
	for _, k := range []string{"1", "2", "3"} {
		r.begin(k, a)
	}
	for _, k := range []string{"1", "2", "3"} {
		if kind, _ := r.begin(k, a); kind != dupRunning {
			t.Fatalf("running id %s forgotten", k)
		}
	}
	r.forget("1")
	if k, _ := r.begin("1", a); k != dupNew {
		t.Fatal("forgotten id not new")
	}
	if !strings.Contains(dupKind(dupDone).String(), "done") {
		t.Fatal(dupKind(dupDone).String())
	}
}
