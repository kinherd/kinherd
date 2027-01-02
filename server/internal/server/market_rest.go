// SPDX-License-Identifier: Apache-2.0

package server

import (
	"fmt"
	"math"
	"net/http"
	"slices"
	"sync"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
)

// A device rests for a buyer it does not know after too many runs that nobody was charged for (docs/CREDITS.md, "When a
// device rests"). It is then not offered to that buyer, or to nobody, until the runs are restWindow old.
const (
	restWindow     = 10 * time.Minute
	restBuyerRuns  = 5    // ended on the buyer's side
	restDeviceRuns = 3    // ended on the device's side
	restPairs      = 8192 // pairs of a buyer and a device in one half of the memory
)

// runSide is who ended a run that reached another account's device without a charge.
type runSide int

const (
	sideNobody runSide = iota // the run was served, or the hub or a device that is busy or paused ended it
	sideBuyer
	sideDevice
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
		return sideNobody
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

// restWhy is why a device rests.
type restWhy int

const (
	restNot restWhy = iota
	restBuyer
	restDevice
	restAll // two buyers had enough of the device: it rests for everybody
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
}

type restHalf struct {
	runs map[restPair]restRuns
	away map[int64]restAway // by the node's key: no more entries than runs
}

type restPair struct{ buyer, node int64 } // the buyer's account, the node's key

// restRuns are the times of a pair's last runs without a charge, oldest first.
type restRuns struct {
	buyer  [restBuyerRuns]time.Time
	device [restDeviceRuns]time.Time
}

// restAway are the two buyers for whom a device rests longest because of its own side.
type restAway [2]restFor

type restFor struct {
	buyer int64
	until time.Time
}

// pushRun adds a run to the last ones and returns until when they make the device rest.
func pushRun(last []time.Time, now time.Time) time.Time {
	copy(last, last[1:])
	last[len(last)-1] = now
	return restUntil(last)
}

func restUntil(last []time.Time) time.Time {
	if last[0].IsZero() {
		return time.Time{}
	}
	return last[0].Add(restWindow)
}

// note remembers a run of buyer on node that side ended without a charge.
func (b *restBook) note(buyer, node int64, side runSide, now time.Time) {
	if side == sideNobody {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	k := restPair{buyer, node}
	r, here := b.now.runs[k]
	if !here {
		r = b.old.runs[k]
		if len(b.now.runs) >= restPairs {
			b.old, b.now = b.now, restHalf{}
		}
		if b.now.runs == nil {
			b.now = restHalf{map[restPair]restRuns{}, map[int64]restAway{}}
		}
	}
	if side == sideBuyer {
		pushRun(r.buyer[:], now)
	} else if until := pushRun(r.device[:], now); now.Before(until) {
		a := b.away(node)
		i := slices.IndexFunc(a[:], func(x restFor) bool { return x.buyer == buyer })
		if i < 0 { // in the place of the one that ends first
			i = slices.IndexFunc(a[:], func(x restFor) bool { return x.until.Equal(a.both()) })
		}
		a[i] = restFor{buyer, until}
		b.now.away[node] = a
	}
	b.now.runs[k] = r
}

// both is until when the device rests for both.
func (a restAway) both() time.Time {
	if a[0].until.Before(a[1].until) {
		return a[0].until
	}
	return a[1].until
}

func (b *restBook) away(node int64) restAway {
	if a, ok := b.now.away[node]; ok {
		return a
	}
	return b.old.away[node]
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
	k := restPair{buyer, node}
	r, here := b.now.runs[k]
	if !here {
		r = b.old.runs[k]
	}
	longest(restUntil(r.buyer[:]), restBuyer)
	longest(restUntil(r.device[:]), restDevice)
	longest(b.away(node).both(), restAll)
	return out
}

// awake keeps the offers that do not rest for buyer. Devices the buyer knows never rest. soonest is the rest of those left
// out that ends first.
func (b *restBook) awake(buyer int64, os []offer, now time.Time) (keep []offer, soonest rest) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if len(b.now.runs) == 0 {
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

// restRefusal answers a run on a device that rests: the keys name the others, and when there is none the answer says so.
func (s *Server) restRefusal(b buyer, model, shown string, r rest, now time.Time) *apierr.Failure {
	b.run = false
	if _, f := s.offers(b, model, s.nodes.Candidates(model)); f != nil && f.Code == apierr.RateLimited {
		return f
	}
	return apierr.Fail(apierr.JobKeyUnknown, "node %s takes none of your requests for the next %s: %s. You were not charged, fetch GET /v1/sealing/keys?model=%s for other devices",
		shown, r.minutes(now), r.reason(), model)
}
