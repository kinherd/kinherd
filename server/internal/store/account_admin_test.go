// SPDX-License-Identifier: Apache-2.0

package store

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

// fillOwner gives account u a row in every owner-scoped table: client and node keys, a team with a key limit and
// a fired alert, alert settings, a group with a member and a share, a membership in other's group, a listing, a
// pending approval, a device request, a device probe, a session and the disabled-keys marker.
func fillOwner(t *testing.T, s *Store, u User, other User) {
	t.Helper()
	now := time.Now().UnixMilli()
	_, _, err := s.CreateOwnerKey("pepper", NewKey{Owner: u.Owner, Name: u.Handle + ".laptop", Kind: KindClient}, 10)
	if err != nil {
		t.Fatal(err)
	}
	node, _, err := s.CreateOwnerKey("pepper", NewKey{Owner: u.Owner, Name: u.Handle + ".pi", Kind: KindNode}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CreateSession(u.ID, "10.0.0.1", "test", time.Hour); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) int64 {
		t.Helper()
		res, err := s.db.Exec(q, args...)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	team := exec(`INSERT INTO teams(owner_id,name,created_at) VALUES(?,?,?)`, u.Owner, "t-"+u.Handle, now)
	exec(`INSERT INTO key_limits(key_id,team_id) VALUES(?,?)`, node.ID, team)
	exec(`INSERT INTO alerts_fired(scope,scope_id,window_start,threshold,fired_at,spent,max_budget) VALUES('team',?,0,50,?,1,2)`, team, now)
	exec(`INSERT INTO alerts_fired(scope,scope_id,window_start,threshold,fired_at,spent,max_budget) VALUES('key',?,0,50,?,1,2)`, node.ID, now)
	exec(`INSERT INTO alert_configs(owner_id,thresholds,updated_at) VALUES(?,'[50]',?)`, u.Owner, now)
	group := exec(`INSERT INTO groups_(owner_id,name,created_at) VALUES(?,?,?)`, u.Owner, "g-"+u.Handle, now)
	exec(`INSERT INTO group_members(group_id,owner_id,status,invited_at) VALUES(?,?,'active',?)`, group, other.Owner, now)
	exec(`INSERT INTO group_shares(group_id,key_id) VALUES(?,?)`, group, node.ID)
	exec(`INSERT INTO listings(owner_id,node,model,price,visibility,updated_at) VALUES(?,?,'m',0,'private',?)`, u.Owner, node.Name, now)
	exec(`INSERT INTO node_approvals(key_id,node_name,status,source,created_at) VALUES(?,?,'pending','device',?)`, node.ID, node.Name, now)
	exec(`INSERT INTO device_auth(device_hash,user_hash,created_at,expires_at,interval_sec,status,owner_id) VALUES(?,?,?,?,5,'approved',?)`,
		"d-"+u.Handle, "u-"+u.Handle, now, now+60000, u.Owner)
	exec(`INSERT INTO node_probes(node,key_id,probe,received_at) VALUES(?,?,'{}',?)`, node.Name, node.ID, now)
	exec(`INSERT INTO meta(k,v) VALUES(?,'1')`, fmt.Sprintf("accounts.disabledKeys.%d", u.Owner))
}

// ownerRows counts u's rows in every owner-scoped table that DeleteAccount clears.
func ownerRows(t *testing.T, s *Store, u User) map[string]int {
	t.Helper()
	keys := `(SELECT id FROM keys WHERE owner_id=?)`
	queries := map[string]struct {
		q    string
		args []any
	}{
		"users":            {`SELECT COUNT(*) FROM users WHERE owner_id=?`, []any{u.Owner}},
		"passkeys":         {`SELECT COUNT(*) FROM passkeys WHERE user_id=?`, []any{u.ID}},
		"recovery_codes":   {`SELECT COUNT(*) FROM recovery_codes WHERE user_id=?`, []any{u.ID}},
		"account_sessions": {`SELECT COUNT(*) FROM account_sessions WHERE user_id=?`, []any{u.ID}},
		"account_limits":   {`SELECT COUNT(*) FROM account_limits WHERE owner_id=?`, []any{u.Owner}},
		"active keys":      {`SELECT COUNT(*) FROM keys WHERE owner_id=? AND (revoked_at IS NULL OR enabled=1)`, []any{u.Owner}},
		"teams":            {`SELECT COUNT(*) FROM teams WHERE owner_id=?`, []any{u.Owner}},
		"key_limits":       {`SELECT COUNT(*) FROM key_limits WHERE key_id IN ` + keys, []any{u.Owner}},
		"alerts_fired":     {`SELECT COUNT(*) FROM alerts_fired WHERE scope='key' AND scope_id IN ` + keys, []any{u.Owner}},
		"alert_configs":    {`SELECT COUNT(*) FROM alert_configs WHERE owner_id=?`, []any{u.Owner}},
		"groups_":          {`SELECT COUNT(*) FROM groups_ WHERE owner_id=?`, []any{u.Owner}},
		"group_members":    {`SELECT COUNT(*) FROM group_members WHERE owner_id=? OR group_id IN (SELECT id FROM groups_ WHERE owner_id=?)`, []any{u.Owner, u.Owner}},
		"group_shares":     {`SELECT COUNT(*) FROM group_shares WHERE key_id IN ` + keys, []any{u.Owner}},
		"listings":         {`SELECT COUNT(*) FROM listings WHERE owner_id=?`, []any{u.Owner}},
		"node_approvals":   {`SELECT COUNT(*) FROM node_approvals WHERE key_id IN ` + keys, []any{u.Owner}},
		"device_auth":      {`SELECT COUNT(*) FROM device_auth WHERE owner_id=?`, []any{u.Owner}},
		"node_probes":      {`SELECT COUNT(*) FROM node_probes WHERE key_id IN ` + keys, []any{u.Owner}},
		"meta":             {`SELECT COUNT(*) FROM meta WHERE k=?`, []any{fmt.Sprintf("accounts.disabledKeys.%d", u.Owner)}},
	}
	out := map[string]int{}
	for name, q := range queries {
		var n int
		if err := s.db.QueryRow(q.q, q.args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		out[name] = n
	}
	return out
}

func TestDeleteAccountLeavesNoOwnerRows(t *testing.T) {
	s := open(t)
	alice, _ := newAccount(t, s, "alice", "")
	bob, _ := newAccount(t, s, "bob", "")
	fillOwner(t, s, alice, bob)
	fillOwner(t, s, bob, alice) // alice is also a member of bob's group
	for name, n := range ownerRows(t, s, alice) {
		if n == 0 {
			t.Fatalf("setup: alice has no %s rows", name)
		}
	}
	bobBefore := ownerRows(t, s, bob)

	if _, _, err := s.DeleteAccount(alice.ID, "Alice", "admin", "10.0.0.9"); !errors.Is(err, ErrConfirmHandle) {
		t.Fatalf("wrong confirmation: %v", err)
	}
	if _, _, err := s.DeleteAccount(alice.ID, "bob", "admin", "10.0.0.9"); !errors.Is(err, ErrConfirmHandle) {
		t.Fatalf("another account's handle: %v", err)
	}
	if _, _, err := s.DeleteAccount(99999, "alice", "admin", ""); !errors.Is(err, ErrNoUser) {
		t.Fatalf("missing account: %v", err)
	}
	u, revoked, err := s.DeleteAccount(alice.ID, "alice", "admin", "10.0.0.9")
	if err != nil || u.Handle != "alice" || len(revoked) != 2 {
		t.Fatalf("delete: %+v %v %v", u, revoked, err)
	}
	for name, n := range ownerRows(t, s, alice) {
		if n != 0 {
			t.Errorf("alice still has %d %s row(s)", n, name)
		}
	}
	var membership int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM group_members WHERE owner_id=?`, alice.Owner).Scan(&membership)
	if membership != 0 {
		t.Error("alice is still a member of bob's group")
	}
	bobAfter := ownerRows(t, s, bob)
	// the only changes to bob: alice's group (where bob was a member) and alice's membership in bob's group went
	bobBefore["group_members"] -= 2
	for name, n := range bobBefore {
		if bobAfter[name] != n {
			t.Errorf("bob's %s: %d, want %d", name, bobAfter[name], n)
		}
	}
	// history stays: the revoked keys, the owner (the handle stays reserved) and the event
	var keys int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM keys WHERE owner_id=? AND revoked_at IS NOT NULL`, alice.Owner).Scan(&keys)
	if keys != 2 {
		t.Fatalf("revoked keys kept: %d", keys)
	}
	if _, err := s.Owner(alice.Owner); err != nil {
		t.Fatal("owner row removed")
	}
	if s.HandleAvailable("alice") {
		t.Fatal("a deleted account's handle is free again")
	}
	ev, _ := s.AccountEvents(alice.Owner, 10)
	if len(ev) == 0 || ev[0].Event != "account-deleted" || ev[0].Actor != "admin" || ev[0].IP != "10.0.0.9" {
		t.Fatalf("event %+v", ev)
	}
	if _, err := s.User(alice.ID); !errors.Is(err, ErrNoUser) {
		t.Fatal("user row kept")
	}
}

func TestAccountPolicyAndPage(t *testing.T) {
	s := open(t)
	if s.MaxAccounts(50) != 50 {
		t.Fatal("default cap")
	}
	for _, bad := range []struct {
		reg string
		max int
	}{{"public", 0}, {"", -1}, {"", MaxAccountsLimit + 1}} {
		if err := s.SetAccountPolicy(bad.reg, bad.max); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
	if err := s.SetAccountPolicy("", 2); err != nil || s.MaxAccounts(50) != 2 || s.RegistrationPolicy("") != RegistrationInvite {
		t.Fatalf("cap only: %v", err)
	}
	if err := s.SetAccountPolicy(RegistrationOpen, 0); err != nil || s.MaxAccounts(50) != 2 || s.RegistrationPolicy("") != RegistrationOpen {
		t.Fatalf("policy only: %v", err)
	}
	a, _ := newAccount(t, s, "alice", "")
	newAccount(t, s, "bob", "")
	if _, _, err := s.CreateOwnerKey("pepper", NewKey{Owner: a.Owner, Name: "alice.k", Kind: KindClient}, 10); err != nil {
		t.Fatal(err)
	}
	page, total, err := s.AccountsPage(1, 0)
	if err != nil || total != 2 || len(page) != 1 || page[0].Handle != "alice" || page[0].Keys != 1 || page[0].Nodes != 0 ||
		page[0].Passkeys != 1 || page[0].Limits.MaxKeys != 3 {
		t.Fatalf("page %+v %d %v", page, total, err)
	}
	if page, _, _ := s.AccountsPage(10, 1); len(page) != 1 || page[0].Handle != "bob" || page[0].LastSeen != nil {
		t.Fatalf("second page %+v", page)
	}
}
