// SPDX-License-Identifier: Apache-2.0

package releases

import (
	"math/rand/v2"
	"strconv"
	"testing"
)

// TestVersionOrderProperties checks CompareVersions over random versions, some of them unparseable: it is a total order
// (reflexive, antisymmetric, transitive), the core compares numerically field by field, and a pre-release sorts
// before its release. Pre-release identifiers compare as plain strings by design (rc.10 < rc.2), so that is not
// asserted here.
func TestVersionOrderProperties(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 3))
	num := func() int { return []int{0, 1, 2, 9, 10, 11, 99, 100, 123456}[r.IntN(9)] }
	pres := []string{"", "", "rc.1", "rc.2", "rc.10", "alpha", "alpha.1", "beta", "0", "1"}
	type v struct {
		s    string
		core [3]int
		pre  string
		ok   bool
	}
	gen := func() v {
		if r.IntN(10) == 0 {
			return v{s: []string{"", "x", "1.2", "1.2.3.4", "a.b.c", "1..2"}[r.IntN(6)]}
		}
		x := v{core: [3]int{num(), num(), num()}, pre: pres[r.IntN(len(pres))], ok: true}
		x.s = strconv.Itoa(x.core[0]) + "." + strconv.Itoa(x.core[1]) + "." + strconv.Itoa(x.core[2])
		if x.pre != "" {
			x.s += "-" + x.pre
		}
		if r.IntN(4) == 0 {
			x.s = "v" + x.s
		}
		return x
	}
	sign := func(i int) int { return max(-1, min(1, i)) }
	vs := make([]v, 300)
	for i := range vs {
		vs[i] = gen()
	}
	for _, a := range vs {
		if c := CompareVersions(a.s, a.s); c != 0 {
			t.Fatalf("not reflexive: %q vs itself = %d", a.s, c)
		}
		for _, b := range vs {
			ab, ba := sign(CompareVersions(a.s, b.s)), sign(CompareVersions(b.s, a.s))
			if ab != -ba {
				t.Fatalf("not antisymmetric: %q %q: %d %d", a.s, b.s, ab, ba)
			}
			if !a.ok || !b.ok {
				if a.ok != b.ok && ab != map[bool]int{true: 1, false: -1}[a.ok] {
					t.Fatalf("unparseable must sort first: %q %q = %d", a.s, b.s, ab)
				}
				continue
			}
			for i := 0; i < 3; i++ {
				if a.core[i] != b.core[i] {
					want := -1
					if a.core[i] > b.core[i] {
						want = 1
					}
					if ab != want {
						t.Fatalf("core order: %q vs %q = %d, want %d", a.s, b.s, ab, want)
					}
					break
				}
			}
			if a.core == b.core && a.pre != "" && b.pre == "" && ab != -1 {
				t.Fatalf("pre-release %q must sort before release %q", a.s, b.s)
			}
		}
	}
	for i := 0; i < 20000; i++ {
		a, b, c := vs[r.IntN(len(vs))].s, vs[r.IntN(len(vs))].s, vs[r.IntN(len(vs))].s
		if CompareVersions(a, b) <= 0 && CompareVersions(b, c) <= 0 && CompareVersions(a, c) > 0 {
			t.Fatalf("not transitive: %q <= %q <= %q but %q > %q", a, b, c, a, c)
		}
	}
}
