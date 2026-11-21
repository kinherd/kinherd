// SPDX-License-Identifier: Apache-2.0

package envcompat

import (
	"os"
	"testing"
)

func TestApply(t *testing.T) {
	t.Setenv("AIGW_ENVCOMPAT_A", "old")
	t.Setenv("KINHERD_ENVCOMPAT_A", "new")
	t.Setenv("AIGW_ENVCOMPAT_B", "kept")
	t.Setenv("KINHERD_ENVCOMPAT_C", "")
	t.Setenv("AIGW_ENVCOMPAT_C", "overridden by an empty KINHERD_")
	Apply()
	if got := os.Getenv("AIGW_ENVCOMPAT_A"); got != "new" {
		t.Fatalf("A = %q, want the KINHERD_ value", got)
	}
	if got := os.Getenv("AIGW_ENVCOMPAT_B"); got != "kept" {
		t.Fatalf("B = %q, want the AIGW_ value", got)
	}
	if got, ok := os.LookupEnv("AIGW_ENVCOMPAT_C"); !ok || got != "" {
		t.Fatalf("C = %q, %v; want empty", got, ok)
	}
}
