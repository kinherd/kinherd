// SPDX-License-Identifier: Apache-2.0

package sealing

import (
	"errors"
	"math/rand/v2"
	"testing"
	"time"
)

// TestReplayGuardModel checks ReplayGuard against a small reference model over random request sequences with a
// clock that never goes back: a request is stale exactly when |now − iat| > MaxSkew; a fresh request whose enc was
// accepted before with until = iat₀ + 2·MaxSkew still ahead is a replay; otherwise it is accepted unless the live
// entries (until > now) already fill the guard (busy). The safety property behind it: no enc is accepted twice while
// it could still pass the freshness check.
func TestReplayGuardModel(t *testing.T) {
	const runs, steps, max = 200, 400, 8
	base := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	for seed := uint64(1); seed <= runs; seed++ {
		r := rand.New(rand.NewPCG(seed, 0x5eed))
		g := NewReplayGuard(max)
		check := wallClock(g, base)
		until := map[[32]byte]time.Time{} // the model: enc → forget after
		var used [][32]byte
		now := base
		for step := 0; step < steps; step++ {
			now = now.Add(time.Duration(r.IntN(120)) * time.Second) // never back
			iat := now.Add(time.Duration(r.IntN(2*int(MaxSkew/time.Second)+200)-int(MaxSkew/time.Second)-100) * time.Second)
			var enc [32]byte
			if len(used) > 0 && r.IntN(2) == 0 {
				enc = used[r.IntN(len(used))] // try a replay
			} else {
				for i := range enc {
					enc[i] = byte(r.Uint32())
				}
				used = append(used, enc)
			}
			err := check(&Request{IssuedAt: iat, Enc: enc[:]}, now)

			live := 0
			for _, u := range until {
				if now.Before(u) {
					live++
				}
			}
			var want error
			switch d := now.Sub(iat); {
			case d > MaxSkew || d < -MaxSkew:
				want = ErrStale
			case now.Before(until[enc]):
				want = ErrReplay
			case live >= max:
				want = ErrBusy
			}
			if !errors.Is(err, want) || (want == nil && err != nil) {
				t.Fatalf("seed %d step %d: Check(iat=now%+v) = %v, model wants %v (live %d)", seed, step, iat.Sub(now), err, want, live)
			}
			if err == nil {
				until[enc] = iat.Add(2 * MaxSkew)
			}
		}
	}
}

// TestReplayGuardNotBefore: with NotBefore set, nothing issued before it is accepted, however fresh.
func TestReplayGuardNotBefore(t *testing.T) {
	r := rand.New(rand.NewPCG(7, 7))
	start := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	g := NewReplayGuard(0)
	g.NotBefore = start
	for i := 0; i < 2000; i++ {
		now := start.Add(time.Duration(r.IntN(600)) * time.Second)
		iat := now.Add(-time.Duration(r.IntN(int(MaxSkew/time.Second))) * time.Second)
		var enc [32]byte
		for j := range enc {
			enc[j] = byte(r.Uint32())
		}
		err := g.Check(&Request{IssuedAt: iat, Enc: enc[:]}, now)
		if iat.Before(start) != errors.Is(err, ErrStale) || (!iat.Before(start) && err != nil) {
			t.Fatalf("iat %v (start %v): %v", iat, start, err)
		}
	}
}
