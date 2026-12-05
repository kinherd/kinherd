// SPDX-License-Identifier: Apache-2.0

package trust

import (
	"crypto/ed25519"
	"errors"
	"math/rand/v2"
	"slices"
	"testing"
)

// TestApplyChainModel generates random update chains over five keys and checks ApplyChain against a model. The
// chains have wrong prevs, unknown or self-added signers and removals of every trusted key. An update applies
// exactly when:
//   - its serial is above the applied one;
//   - its prev is the applied serial (any prev before the first);
//   - a key trusted *before* it signed it;
//   - it leaves at least one key.
//
// The trusted set becomes (old − remove) ∪ add. The result does not depend on the order the updates arrive in,
// and re-applying the chain changes nothing.
func TestApplyChainModel(t *testing.T) {
	pool := []ed25519.PrivateKey{tkA, tkB, tkC, seedKey(50), seedKey(150)}
	id := func(i int) string { return tkey(pool[i]).KeyID }
	for seed := uint64(1); seed <= 150; seed++ {
		r := rand.New(rand.NewPCG(seed, 17))
		start := State{Keys: []Key{tkey(tkA)}}
		var chain []*Update
		model := map[string]bool{id(0): true}
		var cur int64
		n := int64(2 + r.IntN(7))
		for serial := int64(1); serial <= n; serial++ {
			prev := serial - 1
			if r.IntN(6) == 0 {
				prev = int64(r.IntN(int(serial)))
			}
			var add []Key
			var addIDs, rm []string
			for i := range pool {
				switch r.IntN(5) {
				case 0:
					add, addIDs = append(add, tkey(pool[i])), append(addIDs, id(i))
				case 1:
					rm = append(rm, id(i))
				}
			}
			if r.IntN(6) == 0 { // remove every trusted key and add none: must be refused (empty result)
				add, addIDs, rm = nil, nil, nil
				for k := range model {
					rm = append(rm, k)
				}
			}
			if len(add)+len(rm) == 0 { // an update must change something
				i := r.IntN(len(pool))
				add, addIDs = append(add, tkey(pool[i])), append(addIDs, id(i))
			}
			var signers []ed25519.PrivateKey
			var signerIDs []string
			for i := range pool {
				if r.IntN(3) == 0 {
					signers, signerIDs = append(signers, pool[i]), append(signerIDs, id(i))
				}
			}
			chain = append(chain, signedUpdate(t, serial, prev, add, rm, signers...))

			// the model
			trustedSigner := false
			for _, s := range signerIDs {
				trustedSigner = trustedSigner || model[s]
			}
			next := map[string]bool{}
			for k := range model {
				if !slices.Contains(rm, k) {
					next[k] = true
				}
			}
			for _, k := range addIDs {
				next[k] = true
			}
			if (cur == 0 || prev == cur) && trustedSigner && len(next) > 0 {
				model, cur = next, serial
			}
		}
		want := func(st State) {
			t.Helper()
			var got, exp []string
			for _, k := range st.Keys {
				got = append(got, k.KeyID)
			}
			for k := range model {
				exp = append(exp, k)
			}
			slices.Sort(got)
			slices.Sort(exp)
			if st.Serial != cur || !slices.Equal(got, exp) {
				t.Fatalf("seed %d: state serial %d keys %v, model serial %d keys %v", seed, st.Serial, got, cur, exp)
			}
		}
		st, out := ApplyChain(start, chain, vecNow)
		want(st)
		last := int64(0)
		for _, o := range out {
			if o.Change != nil {
				if o.Serial <= last {
					t.Fatalf("seed %d: applied serial %d after %d", seed, o.Serial, last)
				}
				last = o.Serial
			}
		}
		shuffled := slices.Clone(chain)
		r.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		st2, _ := ApplyChain(start, shuffled, vecNow)
		want(st2)
		for _, u := range chain { // directly too: nothing at or below the applied serial applies again
			if u.Serial <= st.Serial {
				if _, _, err := ApplyUpdate(st, u, vecNow); !errors.Is(err, ErrUpdateStale) {
					t.Fatalf("seed %d: serial %d on top of %d: %v, want ErrUpdateStale", seed, u.Serial, st.Serial, err)
				}
			}
		}
		st3, out3 := ApplyChain(st, chain, vecNow)
		want(st3)
		for _, o := range out3 {
			if o.Change != nil {
				t.Fatalf("seed %d: re-applying the chain applied serial %d again", seed, o.Serial)
			}
		}
	}
}
