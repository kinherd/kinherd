// SPDX-License-Identifier: Apache-2.0

package ticket

import (
	"crypto/ed25519"
	"errors"
	"math/rand/v2"
	"strconv"
	"testing"
	"time"
)

// TestVerifierModel checks Verifier.Use against a model over random use streams of a few tickets (1-3 uses each)
// with a clock that moves forward. A use outside [iat−Skew, exp+Skew] is ErrNotYet / ErrExpired. Inside it, a jti
// is accepted at most AllowedUses times, and each accepted use gets the next sequence number. The cache is pre-filled
// to the sweep threshold, so the expiry sweep runs on every call: it must never forget a jti that could still pass
// the time check (the bug where an evicted live jti could be replayed).
func TestVerifierModel(t *testing.T) {
	priv := vectorKey(t)
	keys := map[string]ed25519.PublicKey{vectorKid: priv.Public().(ed25519.PublicKey)}
	sk := int64(Skew / time.Second)
	for seed := uint64(1); seed <= 20; seed++ {
		r := rand.New(rand.NewPCG(seed, 11))
		base := int64(1_800_000_000)
		now := base
		v := &Verifier{Node: "tv", Keys: keys, Now: func() time.Time { return time.Unix(now, 0) }}
		v.seen = map[string]*seenTicket{}
		for i := 0; i < MaxSeen/2; i++ { // filler that never expires: keeps the cache at the sweep threshold
			v.seen["filler"+strconv.Itoa(i)] = &seenTicket{exp: 1 << 62}
		}
		type tk struct {
			tok  string
			p    Payload
			used int
		}
		var pool []*tk
		for i := 0; i < 12; i++ {
			iat := base + int64(r.IntN(240))
			p := Payload{V: Version, Kid: vectorKid, Sub: "1", Cn: "c", Node: "tv", Model: "m", Ver: "1", Jti: NewJTI(),
				Iat: iat, Exp: iat + 60, Uses: r.IntN(4)} // 0 = absent = 1 use
			tok, err := Sign(priv, p)
			if err != nil {
				t.Fatal(err)
			}
			pool = append(pool, &tk{tok: tok, p: p})
		}
		for step := 0; step < 200; step++ {
			now += int64(r.IntN(6))
			x := pool[r.IntN(len(pool))]
			_, seq, err := v.Use(x.tok, "m")
			var want error
			switch {
			case now > x.p.Exp+sk:
				want = ErrExpired
			case now < x.p.Iat-sk:
				want = ErrNotYet
			case x.used >= x.p.AllowedUses():
				want = ErrReplay
			}
			if !errors.Is(err, want) || (want == nil && err != nil) {
				t.Fatalf("seed %d step %d: use %d of %d at iat%+d: %v, model wants %v", seed, step, x.used+1, x.p.AllowedUses(), now-x.p.Iat, err, want)
			}
			if err == nil {
				x.used++
				if seq != x.used {
					t.Fatalf("seed %d step %d: seq %d, want %d", seed, step, seq, x.used)
				}
			}
		}
	}
}

// TestVerifierFullCache: a full cache refuses new tickets but still serves the remaining uses of a known one.
func TestVerifierFullCache(t *testing.T) {
	priv := vectorKey(t)
	now := time.Unix(1_800_000_000, 0)
	v := &Verifier{Node: "tv", Keys: map[string]ed25519.PublicKey{vectorKid: priv.Public().(ed25519.PublicKey)}, Now: func() time.Time { return now }}
	mk := func(uses int) string {
		tok, _ := Sign(priv, Payload{V: Version, Kid: vectorKid, Node: "tv", Model: "m", Jti: NewJTI(), Iat: now.Unix(), Exp: now.Unix() + 60, Uses: uses})
		return tok
	}
	known := mk(2)
	if _, _, err := v.Use(known, "m"); err != nil {
		t.Fatal(err)
	}
	for i := len(v.seen); i < MaxSeen; i++ {
		v.seen["live"+strconv.Itoa(i)] = &seenTicket{exp: now.Unix() + 60}
	}
	if _, _, err := v.Use(mk(1), "m"); !errors.Is(err, ErrReplay) {
		t.Fatalf("new ticket with a full cache: %v", err)
	}
	if _, seq, err := v.Use(known, "m"); err != nil || seq != 2 {
		t.Fatalf("known ticket's second use: %d %v", seq, err)
	}
}
