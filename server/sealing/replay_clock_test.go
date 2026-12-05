// SPDX-License-Identifier: Apache-2.0

package sealing

import (
	"errors"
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
		g.elapsed = func(time.Time) time.Duration { return real }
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

// An entry is still forgotten once its lifetime has passed in real time, whatever the wall clock says.
func TestReplayGuardForgetsAfterRealLifetime(t *testing.T) {
	t0 := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	g := NewReplayGuard(1)
	var real time.Duration
	g.elapsed = func(time.Time) time.Duration { return real }
	if err := g.Check(&Request{IssuedAt: t0, Enc: make([]byte, 32)}, t0); err != nil {
		t.Fatal(err)
	}
	next := &Request{IssuedAt: t0, Enc: append(make([]byte, 31), 1)}
	real = 2*MaxSkew - time.Second
	if err := g.Check(next, t0); !errors.Is(err, ErrBusy) { // the wall clock stood still; the entry is live
		t.Fatalf("before its lifetime: %v, want ErrBusy", err)
	}
	real = 2 * MaxSkew
	if err := g.Check(next, t0); err != nil {
		t.Fatalf("after its lifetime in real time: %v", err)
	}
}

// In production the guard's clock is monotonic: time.Now() values compare on it.
func TestReplayGuardDefaultClockIsMonotonic(t *testing.T) {
	g := NewReplayGuard(0)
	now := time.Now()
	if d := g.elapsed(now.Add(time.Hour)) - g.elapsed(now); d != time.Hour {
		t.Fatalf("elapsed over an hour: %s", d)
	}
	if g.elapsed(now) < 0 || g.elapsed(now) > time.Minute {
		t.Fatalf("elapsed since the guard was made: %s", g.elapsed(now))
	}
}
