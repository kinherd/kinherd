// SPDX-License-Identifier: Apache-2.0

//go:build race

package probe

// raceEnabled: the race detector slows the bench kernels ~10x, so timing assertions are skipped.
const raceEnabled = true
