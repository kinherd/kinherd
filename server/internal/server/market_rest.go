// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"slices"
	"sync"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
)

// A device rests for a buyer it does not know after too many runs that nobody was charged for (docs/CREDITS.md, "When a
// device rests"). It is then not offered to that buyer, or to nobody, for as long as the runs count.
const (
	restWindow     = 10 * time.Minute
	restBuyerRuns  = 5    // ended on the buyer's side
	restDeviceRuns = 3    // ended on the device's side
	restPairs      = 8192 // pairs of a buyer and a device, and devices, in one half of the memory
)

// runSide is who ended a run on another account's device without a charge, or that the device served it.
type runSide int

const (
	sideNobody runSide = iota // the hub or a device that is busy or paused ended it
	sideBuyer
	sideDevice
	sideServed
)

// sideOf sorts the ending of a priced run; the table in docs/CREDITS.md says the same.
func (s *Server) sideOf(ri *reqInfo, out routed, f *apierr.Failure, sealed bool) runSide {
	switch {
	case s.draining.Load(), ri.node == "": // the hub stops; nothing reached the device
		return sideNobody
	case f != nil && f.Code == apierr.ClientClosed:
		return sideBuyer
	case f != nil: // the time limit, a lost link, an answer that is no JSON object, 401 and 403
		return sideDevice
	case sealed:
		return sideServed
	}
	switch out.status {
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		return sideNobody
	case http.StatusNotFound, http.StatusRequestTimeout, apierr.ClientClosed.Status: // no model, out of time, stopped by itself
		return sideDevice
	}
	if out.status < 400 || out.status >= 500 || out.failure().Name == apierr.JobKeyUnknown.Name { // the hub only passes on a key the device proved
		return sideDevice
	}
	return sideBuyer
}

// timedOut reports whether the time of a run was over, on the hub's clock or the device's.
func timedOut(out routed, f *apierr.Failure) bool {
	if f != nil {
		return f.Code == apierr.Timeout
	}
	return out.status == http.StatusRequestTimeout || out.status == http.StatusGatewayTimeout
}

// restWhy is why a device rests.
type restWhy int

const (
	restNot restWhy = iota
	restBuyer
	restDevice
	restAll // two buyers had enough of the device and it served no other: it rests for everybody
)

// rest is until when a device rests, and why; the zero value: it does not.
type rest struct {
	until time.Time
	why   restWhy
}

// restBook remembers the runs without a charge. It has two halves: when the new one is full it becomes the old one, and
// what the old one held is forgotten, so it never holds more than 2 × restPairs pairs and never has to be searched.
type restBook struct {
	mu       sync.RWMutex
	now, old restHalf
	running  map[restPair][]*restRun // on their way, in the order in which they began
}

type restHalf struct {
	runs  map[restPair]restRuns
	nodes map[int64]restNode // by the node's key
}

// restRun is a run on its way to a device or there. Until behind, a run of the same buyer that began before it was there too.
type restRun struct {
	pair          restPair
	began, behind time.Time
}

type restPair struct{ buyer, node int64 } // the buyer's account, the node's key

// restRuns are until when a pair's runs without a charge count: those that count longest.
type restRuns struct {
	buyer  [restBuyerRuns]time.Time
	device [restDeviceRuns]time.Time
}

// restNode is what decides whether a device rests for everybody.
type restNode struct {
	away   [2]restFor // the two buyers for whom it rests longest because of its own side
	served [3]restFor // the last buyers it served, and until when that counts: one of three is not one of those two
}

type restFor struct {
	buyer int64
	until time.Time
}

// put replaces the entry of f's buyer, or else the one that ends first, if that is not later than f's end.
func put(fs []restFor, f restFor) {
	at := 0
	for i, x := range fs {
		if x.buyer == f.buyer {
			at = i
			break
		}
		if x.until.Before(fs[at].until) {
			at = i
		}
	}
	if fs[at].buyer == f.buyer || !f.until.Before(fs[at].until) {
		fs[at] = f
	}
}

// until is the end of the device's rest for everybody, the zero time when it does not rest.
func (n restNode) until(now time.Time) time.Time {
	if slices.ContainsFunc(n.served[:], func(f restFor) bool {
		return f.until.After(now) && f.buyer != n.away[0].buyer && f.buyer != n.away[1].buyer
	}) {
		return time.Time{}
	}
	if n.away[0].until.Before(n.away[1].until) {
		return n.away[0].until
	}
	return n.away[1].until
}

// countsFor is how long a run counts that ended on the device's side. Three chats to a silent device, one after the other,
// can take longer than restWindow, so a long one counts for four times the time it took.
func countsFor(chat bool, took time.Duration) time.Duration {
	if chat {
		return max(restWindow, 4*took)
	}
	return restWindow
}

// addRun puts a run that counts until then in the place of the one that ends first, and returns until when they all count.
func addRun(runs []time.Time, until time.Time) time.Time {
	first := 0
	for i, t := range runs {
		if t.Before(runs[first]) {
			first = i
		}
	}
	if until.After(runs[first]) {
		runs[first] = until
	}
	return restUntil(runs)
}

// restUntil is until when all of runs count, so that the device rests; the zero time when there are fewer.
func restUntil(runs []time.Time) time.Time { return slices.MinFunc(runs, time.Time.Compare) }

// begin says that a run of buyer is on its way to node; the caller ends it with end.
func (b *restBook) begin(buyer, node int64, now time.Time) *restRun {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.running == nil {
		b.running = map[restPair][]*restRun{}
	}
	r := &restRun{pair: restPair{buyer, node}, began: now}
	b.running[r.pair] = append(b.running[r.pair], r)
	return r
}

func (b *restBook) end(r *restRun, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	all := b.running[r.pair]
	i := slices.Index(all, r)
	for _, later := range all[i+1:] {
		later.behind = now
	}
	if b.running[r.pair] = slices.Delete(all, i, i+1); len(all) == 1 {
		delete(b.running, r.pair)
	}
}

// waited reports whether r spent more than half of its time behind runs of the same buyer: the device may have had no time for it.
func (b *restBook) waited(r *restRun, now time.Time) bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	behind := r.behind
	if b.running[r.pair][0] != r {
		behind = now
	}
	return behind.Sub(r.began) > now.Sub(r.began)/2
}

// note remembers how a run of buyer on node ended; counts is for how long, when it was on the device's side.
func (b *restBook) note(buyer, node int64, side runSide, counts time.Duration, now time.Time) {
	if side == sideNobody {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	k := restPair{buyer, node}
	r, n := b.pair(k), b.node(node)
	if b.now.runs == nil || len(b.now.runs) >= restPairs || len(b.now.nodes) >= restPairs {
		b.old, b.now = b.now, restHalf{map[restPair]restRuns{}, map[int64]restNode{}}
	}
	switch side {
	case sideServed:
		put(n.served[:], restFor{buyer, now.Add(restWindow)})
		b.now.nodes[node] = n
		return
	case sideBuyer:
		addRun(r.buyer[:], now.Add(restWindow))
	case sideDevice:
		if until := addRun(r.device[:], now.Add(counts)); now.Before(until) {
			put(n.away[:], restFor{buyer, until})
			b.now.nodes[node] = n
		}
	}
	b.now.runs[k] = r
}

func (b *restBook) pair(k restPair) restRuns {
	if r, ok := b.now.runs[k]; ok {
		return r
	}
	return b.old.runs[k]
}

func (b *restBook) node(node int64) restNode {
	if n, ok := b.now.nodes[node]; ok {
		return n
	}
	return b.old.nodes[node]
}

// of is the rest of node for buyer; buyer 0 is nobody in particular.
func (b *restBook) of(buyer, node int64, now time.Time) rest {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.ofLocked(buyer, node, now)
}

func (b *restBook) ofLocked(buyer, node int64, now time.Time) (out rest) {
	longest := func(until time.Time, why restWhy) {
		if until.After(now) && until.After(out.until) {
			out = rest{until, why}
		}
	}
	r := b.pair(restPair{buyer, node})
	longest(restUntil(r.buyer[:]), restBuyer)
	longest(restUntil(r.device[:]), restDevice)
	longest(b.node(node).until(now), restAll)
	return out
}

// awake keeps the offers that do not rest for buyer. Devices the buyer knows never rest. soonest is the rest of those left
// out that ends first.
func (b *restBook) awake(buyer int64, os []offer, now time.Time) (keep []offer, soonest rest) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if len(b.now.runs)+len(b.old.runs) == 0 {
		return os, rest{}
	}
	return slices.DeleteFunc(os, func(o offer) bool {
		if o.named {
			return false
		}
		r := b.ofLocked(buyer, o.keyID, now)
		if r.why != restNot && (soonest.why == restNot || r.until.Before(soonest.until)) {
			soonest = r
		}
		return r.why != restNot
	}), soonest
}

// reason says to the buyer why the device rests.
func (r rest) reason() string {
	switch r.why {
	case restBuyer:
		return fmt.Sprintf("%d of your requests reached the device and cost nothing, because it could not open, read or use them or you left before the answer", restBuyerRuns)
	case restDevice:
		return fmt.Sprintf("the device did not answer %d of your requests, or not in a readable way", restDeviceRuns)
	}
	return "the device did not answer requests of several accounts, or not in a readable way"
}

// minutes is how long the rest still lasts, in words.
func (r rest) minutes(now time.Time) string {
	if n := int(math.Ceil(r.until.Sub(now).Minutes())); n > 1 {
		return fmt.Sprintf("%d minutes", n)
	}
	return "1 minute"
}

// refusal is the answer when every device with the model rests for the buyer and r ends first.
func (r rest) refusal(model string, now time.Time) *apierr.Failure {
	return apierr.Fail(apierr.RateLimited, "no device takes your requests for %s now: %s. Try again in %s", model, r.reason(), r.minutes(now)).
		Retry(int(math.Ceil(r.until.Sub(now).Seconds())))
}

// restRefusal answers a run on a device that rests: the keys name the others, and when they name none the answer says why.
func (s *Server) restRefusal(ctx context.Context, b buyer, model, shown string, r rest, now time.Time) *apierr.Failure {
	b.run = false
	if _, f := s.keyOffers(ctx, b, model, now); f != nil {
		return f
	}
	return apierr.Fail(apierr.JobKeyUnknown, "node %s takes none of your requests for the next %s: %s. You were not charged, fetch GET /v1/sealing/keys?model=%s for other devices",
		shown, r.minutes(now), r.reason(), model)
}
