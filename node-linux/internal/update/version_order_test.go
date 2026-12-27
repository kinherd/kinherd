// SPDX-License-Identifier: Apache-2.0

package update

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

var hubReleases = filepath.Join("..", "..", "..", "server", "internal", "releases")

// TestCompareOrderTable checks Compare against the hub's testdata/version_order.json (the hub's CompareVersions test
// reads the same table), so hub and node order every version, pre-releases included, the same way.
func TestCompareOrderTable(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(hubReleases, "testdata", "version_order.json"))
	if err != nil {
		t.Fatal(err)
	}
	var tab struct{ Ascending []string }
	if err := json.Unmarshal(b, &tab); err != nil || len(tab.Ascending) < 2 {
		t.Fatalf("version_order.json: %v (%d versions)", err, len(tab.Ascending))
	}
	for i, a := range tab.Ascending {
		if !validVersion(a) {
			t.Errorf("%q is not a manifest version", a)
		}
		for j, b := range tab.Ascending {
			want := 0
			if i < j {
				want = -1
			} else if i > j {
				want = 1
			}
			if got := Compare(a, b); got != want {
				t.Errorf("Compare(%q, %q) = %d, want %d", a, b, got, want)
			}
		}
	}
}

// TestComparePreIsTheHubs: the node's comparePre, cmpInt and allDigits are the hub's, code for code (comments aside).
func TestComparePreIsTheHubs(t *testing.T) {
	hub, err := os.ReadFile(filepath.Join(hubReleases, "manifest.go"))
	if err != nil {
		t.Fatal(err)
	}
	node, err := os.ReadFile("manifest.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"comparePre", "cmpInt", "allDigits"} {
		re := regexp.MustCompile(`(?ms)^func ` + name + `\(.*?^}$`)
		h, n := re.Find(hub), re.Find(node)
		if h == nil || n == nil {
			t.Fatalf("func %s not found (hub %t, node %t)", name, h != nil, n != nil)
		}
		if string(h) != string(n) {
			t.Errorf("func %s differs from the hub's:\nnode:\n%s\nhub:\n%s", name, n, h)
		}
	}
}

// TestCompareIsTheHubs: Compare and parse (and their ver type) are the hub's CompareVersions and splitVersion, code
// for code, once the hub's names are read as the node's. The order table covers valid versions only; this also
// covers the loose and unparseable forms.
func TestCompareIsTheHubs(t *testing.T) {
	hub, err := os.ReadFile(filepath.Join(hubReleases, "manifest.go"))
	if err != nil {
		t.Fatal(err)
	}
	node, err := os.ReadFile("manifest.go")
	if err != nil {
		t.Fatal(err)
	}
	hub = bytes.ReplaceAll(hub, []byte("splitVersion("), []byte("parse("))
	hub = bytes.ReplaceAll(hub, []byte("CompareVersions("), []byte("Compare("))
	for _, head := range []string{"func Compare(", "func parse(", "type ver "} {
		re := regexp.MustCompile(`(?ms)^` + regexp.QuoteMeta(head) + `.*?^}$`)
		h, n := re.Find(hub), re.Find(node)
		if h == nil || n == nil {
			t.Fatalf("%s not found (hub %t, node %t)", head, h != nil, n != nil)
		}
		if string(h) != string(n) {
			t.Errorf("%s differs from the hub's:\nnode:\n%s\nhub:\n%s", head, n, h)
		}
	}
}
