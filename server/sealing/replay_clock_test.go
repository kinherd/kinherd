// SPDX-License-Identifier: Apache-2.0

package sealing

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// F1: a step of the wall clock does not let a sealed request through twice. The node's wall clock jumps forward
// (bad NTP, a wrong RTC at boot) and is then corrected; in real time only a minute passes, so the first request is
// still remembered when it is fresh again. The guard's elapsed time is the monotonic one; here the test sets it.
func TestReplayGuardSurvivesWallClockSteps(t *testing.T) {
	t0 := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	for _, jump := range []time.Duration{2 * time.Hour, 2*MaxSkew + time.Second, 24 * time.Hour, -2 * time.Hour} {
		g := NewReplayGuard(0)
		var real time.Duration // monotonic time since t0
		g.elapsed = func() time.Duration { return real }
		victim := &Request{IssuedAt: t0, Enc: make([]byte, 32)}
		if err := g.Check(victim, t0); err != nil {
			t.Fatal(err)
		}
		real = 30 * time.Second // the wall clock steps by jump; a request issued at the stepped time arrives
		other := &Request{IssuedAt: t0.Add(jump), Enc: append(make([]byte, 31), 1)}
		if err := g.Check(other, t0.Add(jump)); err != nil {
			t.Fatalf("jump %s: %v", jump, err)
		}
		real = time.Minute // the clock is corrected
		if err := g.Check(victim, t0.Add(time.Minute)); !errors.Is(err, ErrReplay) {
			t.Fatalf("jump %s: the same sealed request was accepted again after the clock stepped back (%v)", jump, err)
		}
	}
}

// The whole lifetime counts, not just MaxSkew: a request issued just under MaxSkew ahead of the node's clock is
// remembered for almost 3·MaxSkew, even when the wall clock jumps forward after MaxSkew of real time.
func TestReplayGuardKeepsTheFullLifetime(t *testing.T) {
	t0 := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	g := NewReplayGuard(0)
	var real time.Duration
	g.elapsed = func() time.Duration { return real }
	victim := &Request{IssuedAt: t0.Add(MaxSkew - time.Second), Enc: make([]byte, 32)}
	if err := g.Check(victim, t0); err != nil {
		t.Fatal(err)
	}
	real = MaxSkew + 30*time.Second
	jumped := t0.Add(2 * time.Hour)
	if err := g.Check(&Request{IssuedAt: jumped, Enc: append(make([]byte, 31), 1)}, jumped); err != nil {
		t.Fatal(err)
	}
	real = MaxSkew + time.Minute // corrected: the victim is fresh again
	if err := g.Check(victim, t0.Add(MaxSkew+time.Minute)); !errors.Is(err, ErrReplay) {
		t.Fatalf("accepted again within its lifetime: %v, want ErrReplay", err)
	}
}

// An entry is forgotten once its lifetime has passed on both clocks, and not before.
func TestReplayGuardForgetsAfterBothClocks(t *testing.T) {
	t0 := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	g := NewReplayGuard(1)
	var real time.Duration
	g.elapsed = func() time.Duration { return real }
	if err := g.Check(&Request{IssuedAt: t0, Enc: make([]byte, 32)}, t0); err != nil {
		t.Fatal(err)
	}
	at := func(now time.Time) error { // a new request issued at now
		return g.Check(&Request{IssuedAt: now, Enc: append(make([]byte, 31), byte(now.Unix()))}, now)
	}
	real = 2*MaxSkew - time.Second
	if err := at(t0.Add(2*MaxSkew - time.Second)); !errors.Is(err, ErrBusy) {
		t.Fatalf("before its lifetime on both clocks: %v, want ErrBusy (the entry is live)", err)
	}
	real = 3 * MaxSkew // real time is past the lifetime, the wall clock is not: kept
	if err := at(t0.Add(time.Minute)); !errors.Is(err, ErrBusy) {
		t.Fatalf("wall clock behind: %v, want ErrBusy (the entry is kept)", err)
	}
	real = 6 * MaxSkew // both clocks past it
	if err := at(t0.Add(2 * MaxSkew)); err != nil {
		t.Fatalf("after its lifetime on both clocks: %v", err)
	}
}

// F1, the other way: the real lifetime has passed, but the wall clock was set back so the request is fresh again.
func TestReplayGuardSurvivesClockSetBackAfterLifetime(t *testing.T) {
	t0 := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	g := NewReplayGuard(0)
	var real time.Duration
	g.elapsed = func() time.Duration { return real }
	victim := &Request{IssuedAt: t0, Enc: make([]byte, 32)}
	if err := g.Check(victim, t0); err != nil {
		t.Fatal(err)
	}
	real = 2*MaxSkew + time.Hour // an hour later in real time; the node's clock now reads t0 + 1 min
	if err := g.Check(victim, t0.Add(time.Minute)); !errors.Is(err, ErrReplay) {
		t.Fatalf("replayed after the clock was set back: %v, want ErrReplay", err)
	}
}

// In production the guard's clock is its own monotonic one: it starts with a monotonic reading and never reads the
// caller's now.
func TestReplayGuardDefaultClockIsMonotonic(t *testing.T) {
	g := NewReplayGuard(0)
	if !strings.Contains(g.born.String(), " m=") {
		t.Fatalf("the guard's start time has no monotonic reading: %s", g.born)
	}
	a := g.elapsed()
	b := g.elapsed()
	if a < 0 || b < a || b > time.Minute {
		t.Fatalf("elapsed since the guard was made: %s then %s", a, b)
	}
}

// F1, the caller's clock: expiry must not follow the now the caller passes. A now without a monotonic reading
// (t.UTC(), t.Round(0), a parsed or built time) jumps forward by two hours and is then corrected; with the default
// clock only a moment of real time has passed, so the first request is still remembered.
func TestReplayGuardIgnoresTheCallersClock(t *testing.T) {
	for _, base := range []time.Time{
		time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC),
		time.Now().UTC(),
		time.Now().Round(0),
	} {
		g := NewReplayGuard(0)
		victim := &Request{IssuedAt: base, Enc: make([]byte, 32)}
		if err := g.Check(victim, base); err != nil {
			t.Fatal(err)
		}
		jumped := base.Add(2 * time.Hour)
		if err := g.Check(&Request{IssuedAt: jumped, Enc: append(make([]byte, 31), 1)}, jumped); err != nil {
			t.Fatal(err)
		}
		if err := g.Check(victim, base.Add(time.Minute)); !errors.Is(err, ErrReplay) {
			t.Fatalf("base %s: the same sealed request was accepted twice after the caller's clock stepped back (%v)", base, err)
		}
	}
}

// wallClock makes g's elapsed clock follow the wall times a test passes to the returned check, as if the node's clock
// never stepped: tests that drive expiry through now use it, since the guard's own clock is the real monotonic one.
func wallClock(g *ReplayGuard, start time.Time) func(*Request, time.Time) error {
	cur := start
	g.elapsed = func() time.Duration { return cur.Sub(start) }
	return func(r *Request, now time.Time) error { cur = now; return g.Check(r, now) }
}
