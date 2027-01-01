// SPDX-License-Identifier: Apache-2.0

package store

import (
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/export"
)

// A new team never gets the number of a deleted one: it would start with that team's spend, be refused by its cap and
// miss the alerts that fired for the other.
func TestTeamNumbersAreNotUsedAgain(t *testing.T) {
	s := open(t)
	team := func(owner int64, name string) Team {
		t.Helper()
		tm, err := s.CreateTeam(owner, TeamInput{Name: &name, MaxBudget: ptr(50 * credits.Unit)})
		if err != nil {
			t.Fatal(err)
		}
		return tm
	}
	imported := func(handle string) Team {
		t.Helper()
		u, err := s.ImportAccount("p", &export.File{Format: export.Format, Account: export.Account{Handle: handle},
			Teams: []export.Team{{Name: "ml", MaxBudget: ptr(int64(50 * credits.Unit))}}}, ImportOptions{Actor: "admin", Limits: &Limits{MaxKeys: 5, MaxNodes: 5}})
		if err != nil {
			t.Fatal(err)
		}
		ts, err := s.Teams(u.User.Owner)
		if err != nil || len(ts) != 1 {
			t.Fatalf("teams of %s: %+v %v", handle, ts, err)
		}
		return ts[0]
	}
	seen := map[int64]bool{}
	fresh := func(what string, tm Team) {
		t.Helper()
		if seen[tm.ID] {
			t.Errorf("%s has number %d again", what, tm.ID)
		}
		seen[tm.ID] = true
		if spent, err := s.TeamSpend(tm.ID, time.Time{}); err != nil || spent != 0 {
			t.Errorf("%s starts with %s spent (%v)", what, spent, err)
		}
		if ok, err := s.ClaimAlert("team", tm.ID, time.UnixMilli(0), 50, 1, 2); err != nil || !ok {
			t.Errorf("%s: its alert does not fire (%v)", what, err)
		}
	}

	bob, k := budgetKey(t, s, "bob", "app", KeyLimitsInput{})
	first := team(bob.ID, "first")
	fresh("the first team", first)
	if _, err := s.SetKeyLimits(k.ID, KeyLimitsInput{Team: &first.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Reserve(keyHold("h1", bob, k, 40*credits.Unit)); err != nil {
		t.Fatal(err)
	}
	remove := func(owner int64, tm Team) {
		t.Helper()
		if err := s.DeleteTeam(owner, tm.ID); err != nil {
			t.Fatal(err)
		}
	}
	remove(bob.ID, first)
	// as on a hub that deleted the team before it kept the last number
	if _, err := s.DB().Exec(`DELETE FROM meta WHERE k='teams.lastId'`); err != nil {
		t.Fatal(err)
	}
	second := team(bob.ID, "second")
	fresh("a team after a deleted one", second)
	remove(bob.ID, second)
	alice := imported("alice")
	fresh("an imported team after a deleted one", alice)

	// the account goes with all its teams, and nothing but the last number tells of them
	u, err := s.UserByOwner(alice.Owner)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.DeleteAccount(u.ID, "alice", "admin", ""); err != nil {
		t.Fatal(err)
	}
	fresh("a team after a deleted account", team(bob.ID, "third"))
	fresh("an import after that", imported("carol"))

	name := "third"
	if _, err := s.CreateTeam(bob.ID, TeamInput{Name: &name}); err != ErrTeamExists {
		t.Errorf("the same name twice: %v", err)
	}
}
