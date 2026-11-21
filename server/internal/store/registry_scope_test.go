// SPDX-License-Identifier: Apache-2.0

package store

import (
	"path/filepath"
	"testing"
)

// TestMigrateRecipeOwners: recipe statuses filed before their owner was recorded get it from the node's key, and a
// device row only another owner's recipe status filed (as an operator row, then) becomes a node row again; rows
// the operator also filed stay operator rows.
func TestMigrateRecipeOwners(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.db")
	s, err := Open(path, "")
	if err != nil {
		t.Fatal(err)
	}
	bob, err := s.CreateOwner("Bob")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CreateKey("p", NewKey{Name: "bob-tv", Kind: KindNode, Owner: bob.ID}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CreateKey("p", NewKey{Name: "op-tv", Kind: KindNode}); err != nil {
		t.Fatal(err)
	}
	for _, st := range []RecipeStatus{
		{Recipe: "r", Version: 1, Node: "bob-tv", Owner: bob.ID, Device: &Device{Manufacturer: "BobCo", Model: "B"}, Status: "applied"},
		{Recipe: "r", Version: 1, Node: "op-tv", Device: &Device{Manufacturer: "OpCo", Model: "O"}, Status: "applied"},
		{Recipe: "r", Version: 2, Node: "bob-tv", Owner: bob.ID, Device: &Device{Manufacturer: "Shared", Model: "S"}, Status: "applied"},
		{Recipe: "r", Version: 2, Node: "op-tv", Device: &Device{Manufacturer: "Shared", Model: "S"}, Status: "applied"},
	} {
		if err := s.AddRecipeStatus(st); err != nil {
			t.Fatal(err)
		}
	}
	// As the hub filed them before: every recipe device an operator row, no owner on the statuses.
	for _, q := range []string{`UPDATE devices SET provenance='operator'`, `UPDATE recipe_status SET owner_id=0`, `DELETE FROM meta WHERE k='migrate.recipe_owners'`} {
		if _, err := s.DB().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	if s, err = Open(path, ""); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	prov := map[string]string{}
	ds, _ := s.Devices()
	for _, d := range ds {
		prov[d.Manufacturer] = d.Provenance
	}
	if prov["BobCo"] != ProvNode || prov["OpCo"] != ProvOperator || prov["Shared"] != ProvOperator {
		t.Fatalf("provenance after migration: %v", prov)
	}
	var owners []int64
	rows, _ := s.DB().Query(`SELECT owner_id FROM recipe_status WHERE node='bob-tv'`)
	for rows.Next() {
		var o int64
		_ = rows.Scan(&o)
		owners = append(owners, o)
	}
	rows.Close()
	if len(owners) != 2 || owners[0] != bob.ID || owners[1] != bob.ID {
		t.Fatalf("bob's statuses: %v", owners)
	}
	// Bob sees his device row, another account does not; the public list is unchanged by the scoping.
	carol, _ := s.CreateOwner("Carol")
	if mine, _ := s.DevicesFor(bob.ID); !hasMaker(mine, "BobCo") {
		t.Fatalf("bob's own devices: %+v", mine)
	}
	if theirs, _ := s.DevicesFor(carol.ID); hasMaker(theirs, "BobCo") || !hasMaker(theirs, "OpCo") {
		t.Fatalf("carol's devices: %+v", theirs)
	}
}

func hasMaker(ds []Device, m string) bool {
	for _, d := range ds {
		if d.Manufacturer == m {
			return true
		}
	}
	return false
}
