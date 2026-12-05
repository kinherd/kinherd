// SPDX-License-Identifier: Apache-2.0

package node

import (
	"errors"
	"math/rand/v2"
	"testing"
	"time"

	"kinherd.dev/hub/node-linux/internal/trust"
)

// TestRevocationSerialModel offers random lists to a node against a model, with restarts in between. The lists
// vary in serial (around the current one, sometimes far above), content, signer (trusted or not) and expiry. A
// list applies only when it is signed by a trusted publisher, in date, not lower than the applied serial and at
// most RevMaxStep above it. The same serial with the same content only confirms; with other content it is stale.
// The applied serial never goes back, also not across a restart.
func TestRevocationSerialModel(t *testing.T) {
	for seed := uint64(1); seed <= 4; seed++ {
		r := rand.New(rand.NewPCG(seed, 13))
		e := newRevEnv(t)
		n := e.n
		now := time.Now()
		week := now.Add(7 * 24 * time.Hour)
		var cur int64
		content := map[int64]int{} // the model: content variant applied at a serial
		for step := 0; step < 50; step++ {
			if r.IntN(8) == 0 {
				n = e.start(t) // restart: the node reloads its saved list
			}
			serial := cur + int64(r.IntN(9)) - 4
			if r.IntN(6) == 0 {
				serial = cur + RevMaxStep + int64(r.IntN(3)) - 1
			}
			serial = max(serial, 1)
			variant := r.IntN(2)
			var pkgs []map[string]any
			if variant == 1 {
				pkgs = []map[string]any{{"id": "pkg-none", "version": "*"}}
			}
			signer, trusted := e.a, true
			if r.IntN(6) == 0 {
				signer, trusted = e.c, false
			}
			issued, notAfter := now.Add(-time.Hour), week
			fresh := r.IntN(8) != 0
			if !fresh {
				issued, notAfter = now.Add(-48*time.Hour), now.Add(-time.Hour)
			}
			changed, err := n.acceptRevocations(revList(t, signer, serial, issued, notAfter, pkgs, nil), now)

			var want error
			wantChanged := false
			switch v, seen := content[serial]; {
			case !trusted:
				want = trust.ErrRevUntrusted
			case !fresh:
				want = trust.ErrRevExpired
			case cur > 0 && serial > cur+RevMaxStep:
				want = trust.ErrRevInvalid
			case serial < cur:
				want = trust.ErrRevStale
			case serial == cur && seen && v != variant:
				want = trust.ErrRevStale
			case serial == cur:
				// same list: confirmed, nothing changes
			default:
				wantChanged = true
			}
			if !errors.Is(err, want) || (want == nil && err != nil) || changed != wantChanged {
				t.Fatalf("seed %d step %d: serial %d (applied %d) variant %d trusted %v fresh %v: changed %v err %v; model wants changed %v err %v",
					seed, step, serial, cur, variant, trusted, fresh, changed, err, wantChanged, want)
			}
			if wantChanged {
				cur, content[serial] = serial, variant
			}
			if n.rev.file.Serial != cur {
				t.Fatalf("seed %d step %d: applied serial %d, model %d", seed, step, n.rev.file.Serial, cur)
			}
		}
	}
}
