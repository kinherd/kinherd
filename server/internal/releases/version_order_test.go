// SPDX-License-Identifier: Apache-2.0

package releases

import (
	"encoding/json"
	"os"
	"testing"
)

// TestCompareVersionsOrderTable checks CompareVersions against testdata/version_order.json, the table the node's
// Compare test (node-linux/internal/update) reads too: rc.10 sorts after rc.9, numeric pre-release identifiers before
// alphanumeric ones, a release after its pre-releases.
func TestCompareVersionsOrderTable(t *testing.T) {
	b, err := os.ReadFile("testdata/version_order.json")
	if err != nil {
		t.Fatal(err)
	}
	var tab struct{ Ascending []string }
	if err := json.Unmarshal(b, &tab); err != nil || len(tab.Ascending) < 2 {
		t.Fatalf("version_order.json: %v (%d versions)", err, len(tab.Ascending))
	}
	for i, a := range tab.Ascending {
		if !versionRe.MatchString(a) {
			t.Errorf("%q is not a manifest version", a)
		}
		for j, b := range tab.Ascending {
			want := 0
			if i < j {
				want = -1
			} else if i > j {
				want = 1
			}
			if got := CompareVersions(a, b); got != want {
				t.Errorf("CompareVersions(%q, %q) = %d, want %d", a, b, got, want)
			}
		}
	}
}
