// SPDX-License-Identifier: Apache-2.0

package store

import (
	"path/filepath"
	"strings"
	"testing"
)

// A database from before "revoked" recipe statuses is rebuilt once at open: its rows stay, "revoked" is accepted.
func TestRecipeStatusRevokedMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.db")
	s, err := Open(path, "")
	if err != nil {
		t.Fatal(err)
	}
	var def string
	_ = s.DB().QueryRow(`SELECT sql FROM sqlite_master WHERE name='recipe_status'`).Scan(&def)
	old := strings.Replace(strings.Replace(def, `,'revoked')`, `)`, 1), "recipe_status", "recipe_status_old", 1)
	for _, q := range []string{old, `DROP TABLE recipe_status`, `ALTER TABLE recipe_status_old RENAME TO recipe_status`} {
		if _, err := s.DB().Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
	if err := s.AddRecipeStatus(RecipeStatus{Recipe: "tv", Version: 1, Node: "a", Status: "applied"}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddRecipeStatus(RecipeStatus{Recipe: "tv", Version: 1, Node: "b", Status: "revoked"}); err == nil {
		t.Fatal("the old table took revoked")
	}
	s.Close()
	s, err = Open(path, "")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.AddRecipeStatus(RecipeStatus{Recipe: "tv", Version: 1, Node: "b", Status: "revoked"}); err != nil {
		t.Fatal(err)
	}
	if l, _ := s.RecipeStatuses("tv", 0); len(l) != 2 {
		t.Fatalf("rows: %+v", l)
	}
}
