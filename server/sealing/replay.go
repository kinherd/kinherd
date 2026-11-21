// SPDX-License-Identifier: Apache-2.0

package sealing

import (
	"container/heap"
	"fmt"
	"sync"
	"time"
)

// ReplayGuard enforces freshness (|now − iat| ≤ MaxSkew, and iat ≥ NotBefore) and refuses a request whose
// encapsulated key it has already seen, remembering each until iat + 2·MaxSkew (docs/E2E.md §4). Entries expire in
// order (a min-heap on the expiry), so a full guard never scans. Safe for concurrent use.
type ReplayGuard struct {
	// NotBefore, if set, refuses requests issued before it: a node whose job key could outlive a process sets it to
	// its start time, because the previous process's cache is gone.
	NotBefore time.Time

	mu   sync.Mutex
	max  int
	seen map[[32]byte]time.Time // enc → forget after
	exp  expiryHeap
}

type expiry struct {
	until time.Time
	enc   [32]byte
}

type expiryHeap []expiry

func (h expiryHeap) Len() int           { return len(h) }
func (h expiryHeap) Less(i, j int) bool { return h[i].until.Before(h[j].until) }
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
	return &ReplayGuard{max: max, seen: map[[32]byte]time.Time{}}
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
	for len(g.exp) > 0 && !now.Before(g.exp[0].until) { // drop expired entries, oldest first
		e := heap.Pop(&g.exp).(expiry)
		if g.seen[e.enc].Equal(e.until) {
			delete(g.seen, e.enc)
		}
	}
	if until, ok := g.seen[k]; ok && now.Before(until) {
		return fmt.Errorf("%w: this request was already received", ErrReplay)
	}
	if len(g.seen) >= g.max {
		return fmt.Errorf("%w: too many sealed requests in the replay window", ErrBusy)
	}
	until := r.IssuedAt.Add(2 * MaxSkew)
	g.seen[k] = until
	heap.Push(&g.exp, expiry{until, k})
	return nil
}
