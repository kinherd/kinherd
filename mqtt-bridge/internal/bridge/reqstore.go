// SPDX-License-Identifier: Apache-2.0

package bridge

import (
	"sync"
	"time"
)

// reqStore remembers the ids clients give in a JSON request ({"id": …}), per model, so one id runs the model
// at most once while it is remembered: a duplicate gets 409 duplicate_request_running while the first runs,
// the first's stored answer once it is done (or 409 duplicate_request_done when that answer is no longer
// kept), and 409 duplicate_request_mismatch when the payload differs (another request reusing the id).
//
// Memory is bounded: at most max ids (running ids are never dropped, the queue bounds them), answers up to
// maxAnswer bytes each and maxBytes in all, the oldest answers dropped first. A finished id is forgotten
// after ttl; a run that never reached the hub is forgotten at once (forget), so a retry runs it.
type reqStore struct {
	mu        sync.Mutex
	ttl       time.Duration
	max       int
	maxBytes  int
	maxAnswer int
	used      int // bytes of stored answers
	m         map[string]*reqEntry
	answers   []*reqEntry // entries with an answer, oldest first (may hold dropped ones)
	now       func() time.Time
}

type reqEntry struct {
	sum     [32]byte // sha256 of the MQTT payload
	running bool
	at      time.Time // finished at (running: started at)
	answer  []byte    // the published result, nil when not kept
}

type dupKind int

const (
	dupNew      dupKind = iota // not seen: run it
	dupRunning                 // the first is still running
	dupDone                    // the first finished; the answer if still kept
	dupMismatch                // the id was used for a different payload
)

func (k dupKind) String() string {
	return [...]string{"new", "running", "done", "mismatch"}[k]
}

// Answers kept for duplicates: 64 KB each (a result with an embedding is ~15 KB), 8 MB in all.
const (
	maxStoredAnswer  = 64 << 10
	maxStoredAnswers = 8 << 20
)

func newReqStore(ttl time.Duration, max, maxBytes, maxAnswer int) *reqStore {
	return &reqStore{ttl: ttl, max: max, maxBytes: maxBytes, maxAnswer: maxAnswer, m: map[string]*reqEntry{}, now: time.Now}
}

// begin records key as running unless it is known; for a known key it says what the first one is.
func (s *reqStore) begin(key string, sum [32]byte) (dupKind, []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if e, ok := s.m[key]; ok {
		if e.running || now.Sub(e.at) < s.ttl {
			switch {
			case e.sum != sum:
				return dupMismatch, nil
			case e.running:
				return dupRunning, nil
			default:
				return dupDone, e.answer
			}
		}
		s.drop(key, e)
	}
	if len(s.m) >= s.max {
		s.prune(now)
	}
	s.m[key] = &reqEntry{sum: sum, running: true, at: now}
	return dupNew, nil
}

// finish marks key done and keeps answer for duplicates when it fits.
func (s *reqStore) finish(key string, answer []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.m[key]
	if !ok {
		return
	}
	e.running, e.at = false, s.now()
	if len(answer) > s.maxAnswer {
		return
	}
	for s.used+len(answer) > s.maxBytes && len(s.answers) > 0 {
		old := s.answers[0]
		s.answers = s.answers[1:]
		s.used -= len(old.answer)
		old.answer = nil
	}
	e.answer = append([]byte(nil), answer...)
	s.used += len(e.answer)
	s.answers = append(s.answers, e)
	if len(s.answers) > 2*s.max { // compact entries whose answer was dropped elsewhere
		live := s.answers[:0]
		for _, a := range s.answers {
			if a.answer != nil {
				live = append(live, a)
			}
		}
		s.answers = live
	}
}

// held reports whether key belongs to a request that is running or finished within the ttl.
func (s *reqStore) held(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.m[key]
	return ok && (e.running || s.now().Sub(e.at) < s.ttl)
}

// forget drops key: the job never reached the hub, so the same id may run.
func (s *reqStore) forget(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.m[key]; ok {
		s.drop(key, e)
	}
}

func (s *reqStore) drop(key string, e *reqEntry) {
	s.used -= len(e.answer)
	e.answer = nil
	delete(s.m, key)
}

// prune drops expired ids, then (still full) finished ones down to 90 %; running ids stay.
func (s *reqStore) prune(now time.Time) {
	for k, e := range s.m {
		if !e.running && now.Sub(e.at) >= s.ttl {
			s.drop(k, e)
		}
	}
	for k, e := range s.m {
		if len(s.m) < s.max*9/10+1 {
			break
		}
		if !e.running {
			s.drop(k, e)
		}
	}
}
