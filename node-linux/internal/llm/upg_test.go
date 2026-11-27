// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// withAccounts makes db the account database for the rest of the test.
func withAccounts(t *testing.T, db *accountDB) {
	t.Helper()
	old := accounts
	t.Cleanup(func() { accounts = old })
	accounts = func() (*accountDB, error) { return db, nil }
}

// A group counts as the owner's private group only when it is the owner's primary group, has the owner's name, no
// members, and no other account has it as its primary group.
func TestPrivateGroup(t *testing.T) {
	alice := account{"alice", 1000, 1000}
	for _, c := range []struct {
		name string
		db   accountDB
		uid  int
		gid  int
		want bool
	}{
		{"private group", accountDB{users: []account{alice}, groups: []group{{"alice", 1000, nil}}}, 1000, 1000, true},
		{"root's group", accountDB{users: []account{{"root", 0, 0}, {"daemon", 1, 1}}, groups: []group{{"root", 0, nil}, {"daemon", 1, nil}}}, 0, 0, true},
		{"group with members", accountDB{users: []account{alice}, groups: []group{{"alice", 1000, []string{"bob"}}}}, 1000, 1000, false},
		{"macOS staff", accountDB{users: []account{{"ann", 501, 20}}, groups: []group{{"staff", 20, []string{"root"}}}}, 501, 20, false},
		{"name mismatch", accountDB{users: []account{alice}, groups: []group{{"users", 1000, nil}}}, 1000, 1000, false},
		{"gid not the primary", accountDB{users: []account{{"alice", 1000, 100}}, groups: []group{{"alice", 1000, nil}, {"users", 100, nil}}}, 1000, 1000, false},
		{"same name, another uid, same primary gid", accountDB{users: []account{alice, {"alice", 1005, 1000}}, groups: []group{{"alice", 1000, nil}}}, 1000, 1000, false},
		{"another account's primary too", accountDB{users: []account{alice, {"svc", 1001, 1000}}, groups: []group{{"alice", 1000, nil}}}, 1000, 1000, false},
		{"another owner", accountDB{users: []account{alice, {"bob", 1001, 1001}}, groups: []group{{"alice", 1000, nil}, {"bob", 1001, nil}}}, 1000, 1001, false},
		{"unknown user", accountDB{groups: []group{{"alice", 1000, nil}}}, 1000, 1000, false},
		{"unknown group", accountDB{users: []account{alice}}, 1000, 1000, false},
		{"two entries for the gid", accountDB{users: []account{alice}, groups: []group{{"alice", 1000, nil}, {"alice2", 1000, nil}}}, 1000, 1000, false},
		{"two names for the uid", accountDB{users: []account{alice, {"alias", 1000, 1000}}, groups: []group{{"alice", 1000, nil}}}, 1000, 1000, false},
		{"incomplete (NIS compat)", accountDB{users: []account{alice}, groups: []group{{"alice", 1000, nil}}, incomplete: true}, 1000, 1000, false},
	} {
		if got := c.db.privateGroup(c.uid, c.gid); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	if (*accountDB)(nil).privateGroup(0, 0) {
		t.Error("no database: a private group")
	}
}

func TestReadAccounts(t *testing.T) {
	d := tempDir(t)
	pw := writeFile(t, filepath.Join(d, "passwd"), "# comment\nroot:x:0:0:root:/root:/bin/sh\n\nalice:x:1000:1000:Alice,,,:/home/alice:/bin/bash\nbad:x:nope:1:::\n")
	gr := writeFile(t, filepath.Join(d, "group"), "root:x:0:\nstaff:x:50:alice,bob\nalice:x:1000:\n")
	db, err := readAccounts(pw, gr, filepath.Join(d, "no-nsswitch"))
	if err != nil {
		t.Fatal(err)
	}
	if len(db.users) != 2 || len(db.groups) != 3 || !db.incomplete { // the bad line: incomplete
		t.Fatalf("%+v", db)
	}
	db.incomplete = false
	if !db.privateGroup(1000, 1000) || db.privateGroup(1000, 50) || db.groupName(50) != "staff" || len(db.groups[1].members) != 2 {
		t.Fatalf("%+v", db)
	}
	writeFile(t, pw, "root:x:0:0:root:/root:/bin/sh\nalice:x:1000:1000::/home/alice:/bin/bash\n+::::::\n")
	if db, err = readAccounts(pw, gr, filepath.Join(d, "no-nsswitch")); err != nil || !db.incomplete || db.privateGroup(1000, 1000) {
		t.Fatalf("NIS compat entry: %+v %v", db, err)
	}
	writeFile(t, pw, "alice:x:1000:1000::/home/alice:/bin/bash\n")
	writeFile(t, gr, "alice:x:1000:\n+:::\n")
	if db, err = readAccounts(pw, gr, filepath.Join(d, "no-nsswitch")); err != nil || db.privateGroup(1000, 1000) {
		t.Fatalf("NIS compat group entry: %+v %v", db, err)
	}
	if _, err := readAccounts(filepath.Join(d, "none"), gr, filepath.Join(d, "no-nsswitch")); err == nil {
		t.Fatal("missing passwd file read")
	}
}

// The refusal names the group, its gid and the chmod that fixes it; no group-write needs nothing.
func TestGroupWriteMessage(t *testing.T) {
	withAccounts(t, &accountDB{users: []account{{"alice", 1000, 1000}}, groups: []group{{"alice", 1000, nil}, {"staff", 20, []string{"alice"}}}})
	if ok, p := groupWrite(0o644, 1000, 20, "/m"); !ok || p != "" {
		t.Fatalf("not group-writable: %v %q", ok, p)
	}
	if ok, p := groupWrite(0o664, 1000, 1000, "/m"); !ok || p != "" {
		t.Fatalf("private group: %v %q", ok, p)
	}
	if ok, p := groupWrite(0o664, 1000, 20, "/models/m.gguf"); ok || p != "is writable by group staff (gid 20); run: chmod g-w /models/m.gguf" {
		t.Fatalf("staff: %v %q", ok, p)
	}
	if ok, p := groupWrite(0o664, 1000, 7, "/my models/it's"); ok || p != `is writable by its group (gid 7); run: chmod g-w '/my models/it'\''s'` {
		t.Fatalf("unnamed group: %v %q", ok, p)
	}
	old := accounts
	accounts = func() (*accountDB, error) { return nil, os.ErrNotExist }
	defer func() { accounts = old }()
	if ok, p := groupWrite(0o664, 1000, 1000, "/m"); ok || !strings.Contains(p, "chmod g-w /m") {
		t.Fatalf("no account database: %v %q", ok, p)
	}
}

// A directory source for passwd or group in nsswitch.conf means no group counts as private; local sources,
// actions and a missing file do not.
func TestNsswitch(t *testing.T) {
	d := tempDir(t)
	pw := writeFile(t, filepath.Join(d, "passwd"), "alice:x:1000:1000::/home/alice:/bin/sh\n")
	gr := writeFile(t, filepath.Join(d, "group"), "alice:x:1000:\n")
	ns := filepath.Join(d, "nsswitch.conf")
	for _, c := range []struct {
		conf    string
		private bool
	}{
		{"", true},
		{"passwd: files systemd\ngroup: files systemd\nhosts: files dns ldap\n", true},
		{"passwd: compat\ngroup:compat # local\nshadow: files sss\n", true},
		{"passwd: files [NOTFOUND=return] systemd\ngroup: files [ SUCCESS = return ] systemd\n", true},
		{"passwd: files sss\ngroup: files sss\n", false},
		{"passwd: files\ngroup: files ldap\n", false},
		{"passwd: files winbind\ngroup: files\n", false},
		{"group: files nis\n", false},
		{"passwd: files\ngroup: files\ninitgroups: files sss\n", false},
		{"passwd: compat\ngroup: compat\ngroup_compat: nis\n", false},
		{"passwd: files\ngroup: files\ninitgroups: files systemd\n", true},
		{"passwd: files [NOTFOUND=return\n", false},
	} {
		writeFile(t, ns, c.conf)
		db, err := readAccounts(pw, gr, ns)
		if err != nil {
			t.Fatal(err)
		}
		if got := db.privateGroup(1000, 1000); got != c.private {
			t.Errorf("%q: private %v, want %v", c.conf, got, c.private)
		}
	}
	db, err := readAccounts(pw, gr, filepath.Join(d, "missing"))
	if err != nil || !db.privateGroup(1000, 1000) {
		t.Fatalf("no nsswitch.conf (files): %+v %v", db, err)
	}
}
