// SPDX-License-Identifier: Apache-2.0

package sealing

import (
	"container/heap"
	"fmt"
	"sync"
	"time"
)

// ReplayGuard enforces freshness (|now − iat| ≤ MaxSkew, and iat ≥ NotBefore) and refuses a request whose
// encapsulated key it has already seen, remembering each until iat + 2·MaxSkew (docs/E2E.md §4). An entry is
// forgotten only once that lifetime has passed on both clocks: on the monotonic one, counted from the moment the
// request was accepted, so a forward step of the wall clock (NTP, a bad RTC) does not sweep it; and on the wall clock,
// so a clock set back keeps it while it could pass the freshness check again. Entries expire in order (a min-heap
// on the expiry), so a full guard never scans. Safe for concurrent use.
type ReplayGuard struct {
	// NotBefore, if set, refuses requests issued before it: a node whose job key could outlive a process sets it to
	// its start time, because the previous process's cache is gone.
	NotBefore time.Time

	mu   sync.Mutex
	max  int
	seen map[[32]byte]time.Duration // enc → forget once elapsed reaches this
	exp  expiryHeap
	born time.Time
	// elapsed is the time since born at now: monotonic when now carries a monotonic reading (time.Now()), else
	// the wall difference (times built in tests). Tests replace it to step the wall clock alone.
	elapsed func(now time.Time) time.Duration
}

type expiry struct {
	until time.Duration // on the guard's elapsed clock
	wall  time.Time     // iat + 2·MaxSkew
	enc   [32]byte
}

type expiryHeap []expiry

func (h expiryHeap) Len() int           { return len(h) }
func (h expiryHeap) Less(i, j int) bool { return h[i].until < h[j].until }
func (h expiryHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *expiryHeap) Push(x any)        { *h = append(*h, x.(expiry)) }
func (h *expiryHeap) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}

// DefaultReplayEntries bounds a guard's memory (a few MB at most).
const DefaultReplayEntries = 65536

// NewReplayGuard remembers at most max requests (DefaultReplayEntries when max ≤ 0).
func NewReplayGuard(max int) *ReplayGuard {
	if max <= 0 {
		max = DefaultReplayEntries
	}
	g := &ReplayGuard{max: max, seen: map[[32]byte]time.Duration{}, born: time.Now()}
	g.elapsed = func(now time.Time) time.Duration { return now.Sub(g.born) }
	return g
}

// Check accepts r once (ErrStale, ErrReplay, or ErrBusy when full of live entries).
func (g *ReplayGuard) Check(r *Request, now time.Time) error {
	d := now.Sub(r.IssuedAt)
	if d > MaxSkew || d < -MaxSkew {
		return fmt.Errorf("%w: request issued %s from the node's clock (at most %s)", ErrStale, d.Round(time.Second), MaxSkew)
	}
	if !g.NotBefore.IsZero() && r.IssuedAt.Before(g.NotBefore) {
		return fmt.Errorf("%w: request issued before this node started", ErrStale)
	}
	var k [32]byte
	copy(k[:], r.Enc)
	g.mu.Lock()
	defer g.mu.Unlock()
	el := g.elapsed(now)
	for len(g.exp) > 0 && el >= g.exp[0].until { // drop expired entries, oldest first
		e := heap.Pop(&g.exp).(expiry)
		if g.seen[e.enc] != e.until {
			continue // superseded
		}
		if left := e.wall.Sub(now); left > 0 { // the wall clock is behind: keep it until it is past iat + 2·MaxSkew
			e.until = el + left
			g.seen[e.enc] = e.until
			heap.Push(&g.exp, e)
			continue
		}
		delete(g.seen, e.enc)
	}
	if _, ok := g.seen[k]; ok {
		return fmt.Errorf("%w: this request was already received", ErrReplay)
	}
	if len(g.seen) >= g.max {
		return fmt.Errorf("%w: too many sealed requests in the replay window", ErrBusy)
	}
	wall := r.IssuedAt.Add(2 * MaxSkew)
	until := el + wall.Sub(now) // iat + 2·MaxSkew, as time left from now
	g.seen[k] = until
	heap.Push(&g.exp, expiry{until, wall, k})
	return nil
}
