// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// The private-group rule. Debian 13 and Ubuntu 24.04 give each user a group of their own (a user private group)
// and a umask of 0002, so the files and directories a user makes are group-writable by that group alone. The
// node accepts group-write when the group is the owner's private group: its gid is the owner's primary gid, its
// name is the owner's name, it lists no members, and no other account has it as its primary group. Any other
// group-writable file or directory is judged as before (a warning or, where the check is strict, a refusal),
// with a message that names the group and the chmod that fixes it. The node never changes the files itself.
//
// The accounts are read from /etc/passwd and /etc/group only (os/user without cgo reads the same files). When
// /etc/nsswitch.conf names any other source than files, compat or systemd for passwd or group (sss, ldap,
// winbind, nis, ...), no group counts as private: a directory group may reuse a local private group's gid and
// have members, who get that gid at login (fail closed: the usual refusal with the chmod hint). A missing or
// unreadable nsswitch.conf means files, as glibc assumes. Outside what the node can see, and so outside the
// rule: a group password in /etc/gshadow (newgrp), a session that kept the gid of a member since removed, and a
// setgid program the owner made; these are actions of the owner or root.

type account struct {
	name     string
	uid, gid int
}

type group struct {
	name    string
	gid     int
	members []string
}

// accountDB is what /etc/passwd and /etc/group say. incomplete is set when a file has NIS compat entries
// ("+" or "-" lines) or nsswitch.conf names a directory source: the files then do not list every account, and
// no group counts as private.
type accountDB struct {
	users      []account
	groups     []group
	incomplete bool
}

// accounts reads the account database (tests replace it). An error means no group counts as private.
var accounts = func() (*accountDB, error) {
	return readAccounts("/etc/passwd", "/etc/group", "/etc/nsswitch.conf")
}

// accountDBs are the nsswitch databases that decide who is in a group.
var accountDBs = map[string]bool{"passwd": true, "group": true, "initgroups": true, "passwd_compat": true, "group_compat": true}

func readAccounts(passwd, groupFile, nsswitch string) (*accountDB, error) {
	db := &accountDB{incomplete: !filesOnly(nsswitch)}
	err := eachLine(passwd, func(f []string) bool {
		if len(f) < 4 {
			return false
		}
		uid, err1 := strconv.Atoi(f[2])
		gid, err2 := strconv.Atoi(f[3])
		if err1 != nil || err2 != nil {
			return false
		}
		db.users = append(db.users, account{name: f[0], uid: uid, gid: gid})
		return true
	}, &db.incomplete)
	if err != nil {
		return nil, err
	}
	err = eachLine(groupFile, func(f []string) bool {
		if len(f) < 3 {
			return false
		}
		gid, err := strconv.Atoi(f[2])
		if err != nil {
			return false
		}
		g := group{name: f[0], gid: gid}
		if len(f) > 3 && f[3] != "" {
			g.members = strings.Split(f[3], ",")
		}
		db.groups = append(db.groups, g)
		return true
	}, &db.incomplete)
	if err != nil {
		return nil, err
	}
	return db, nil
}

// filesOnly says whether nsswitch.conf (path) has passwd and group read from local files only (files, compat,
// systemd); true when it cannot be read, as glibc then uses files.
func filesOnly(path string) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return true
	}
	for _, l := range strings.Split(string(b), "\n") {
		if i := strings.IndexByte(l, '#'); i >= 0 {
			l = l[:i]
		}
		db, srcs, ok := strings.Cut(l, ":")
		// every database that feeds accounts or group membership (initgroups: supplementary groups; *_compat: the
		// sources behind "compat")
		if db = strings.TrimSpace(db); !ok || !accountDBs[db] {
			continue
		}
		for { // drop the actions such as [NOTFOUND=return]
			i := strings.IndexByte(srcs, '[')
			if i < 0 {
				break
			}
			j := strings.IndexByte(srcs[i:], ']')
			if j < 0 {
				return false // unreadable: fail closed
			}
			srcs = srcs[:i] + " " + srcs[i+j+1:]
		}
		for _, src := range strings.Fields(srcs) {
			switch src {
			case "files", "compat", "systemd":
			default:
				return false
			}
		}
	}
	return true
}

// eachLine calls add with the colon-separated fields of each entry of path. A compat entry or one add cannot
// read marks the database incomplete.
func eachLine(path string, add func([]string) bool, incomplete *bool) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		if strings.HasPrefix(l, "+") || strings.HasPrefix(l, "-") || !add(strings.Split(l, ":")) {
			*incomplete = true
		}
	}
	return sc.Err()
}

// privateGroup says whether gid is the private group of the account with uid.
func (db *accountDB) privateGroup(uid, gid int) bool {
	if db == nil || db.incomplete {
		return false
	}
	var owner *account
	for i, u := range db.users {
		if u.uid == uid {
			if owner != nil {
				return false // two names for one uid: which one owns the group is unclear
			}
			owner = &db.users[i]
		}
	}
	if owner == nil || owner.gid != gid {
		return false
	}
	var g *group
	for i := range db.groups {
		if db.groups[i].gid == gid {
			if g != nil {
				return false // two entries for one gid
			}
			g = &db.groups[i]
		}
	}
	if g == nil || g.name != owner.name || len(g.members) != 0 {
		return false
	}
	for _, u := range db.users {
		if u.gid == gid && u.uid != uid {
			return false // another account has it as its primary group
		}
	}
	return true
}

// groupName is the name /etc/group gives gid, "" when it has none.
func (db *accountDB) groupName(gid int) string {
	if db == nil {
		return ""
	}
	for _, g := range db.groups {
		if g.gid == gid {
			return g.name
		}
	}
	return ""
}

// groupWrite judges the group-write bit of a file or directory owned by uid with group gid: ok when its group
// cannot write it or the group is the owner's private group; else problem says so ("is writable by group staff
// (gid 20); run: chmod g-w PATH").
func groupWrite(perm os.FileMode, uid, gid int, path string) (ok bool, problem string) {
	if perm&0o020 == 0 {
		return true, ""
	}
	db, err := accounts()
	if err == nil && db.privateGroup(uid, gid) {
		return true, ""
	}
	name := ""
	if err == nil {
		name = db.groupName(gid)
	}
	if name == "" {
		return false, fmt.Sprintf("is writable by its group (gid %d); run: chmod g-w %s", gid, shQuote(path))
	}
	return false, fmt.Sprintf("is writable by group %s (gid %d); run: chmod g-w %s", name, gid, shQuote(path))
}

// shQuote quotes s for a shell when it needs it.
func shQuote(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/._-+@%=:,", r))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
