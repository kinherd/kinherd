// SPDX-License-Identifier: Apache-2.0

//go:build linux || darwin

package llm

import (
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

type fakeInfo struct {
	mode     fs.FileMode
	uid, gid uint32
}

func (f fakeInfo) Name() string       { return "x" }
func (f fakeInfo) Size() int64        { return 0 }
func (f fakeInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeInfo) ModTime() time.Time { return time.Time{} }
func (f fakeInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeInfo) Sys() any           { return &syscall.Stat_t{Uid: f.uid, Gid: f.gid} }

func TestPermProblem(t *testing.T) {
	me := os.Getuid()
	other := uint32(me + 1)
	if me == 0 {
		other = 4242
	}
	for _, c := range []struct {
		mode         fs.FileMode
		uid          uint32
		refuse, warn bool
	}{
		{0o600, uint32(me), false, false},
		{0o644, 0, false, false},
		{0o620, uint32(me), false, true},
		{0o664, 0, false, true},
		{0o602, uint32(me), true, false},
		{0o600, other, true, false},
		{fs.ModeDir | 0o755, uint32(me), false, false},
		{fs.ModeDir | 0o775, uint32(me), false, true}, // Homebrew
		{fs.ModeDir | 0o775, 0, false, true},
		{fs.ModeDir | 0o777, uint32(me), true, false},
		{fs.ModeDir | fs.ModeSticky | 0o777, 0, false, false},         // /tmp
		{fs.ModeDir | fs.ModeSticky | 0o777, uint32(me), true, false}, // as root this is the /tmp case above: skipped
		{fs.ModeDir | 0o755, other, true, false},
	} {
		if me == 0 && c.uid == 0 && c.mode == fs.ModeDir|fs.ModeSticky|0o777 && c.refuse {
			t.Log("running as root: a root-owned sticky directory is /tmp, accepted; the own-uid refusal cannot be tested")
			continue
		}
		r, w := permProblem(fakeInfo{c.mode, c.uid, 4243}, me, "/x")
		if (r != "") != c.refuse || (w != "") != c.warn {
			t.Errorf("%v uid %d: refuse %q warn %q", c.mode, c.uid, r, w)
		}
	}
}

// Group-write by the owner's private group is accepted everywhere permProblem looks (also for root's own group);
// by any other group it stays a warning. Others-write is refused whatever the group; a root-owned sticky directory
// such as /tmp is accepted as before.
func TestPermProblemPrivateGroup(t *testing.T) {
	me := os.Getuid()
	withAccounts(t, &accountDB{
		users:  []account{{"me", me, 4243}, {"root", 0, 0}, {"shared", 4300, 4300}, {"svc", 4301, 4300}},
		groups: []group{{"me", 4243, nil}, {"root", 0, nil}, {"crew", 4244, []string{"me"}}, {"shared", 4300, nil}},
	})
	if me == 0 { // the private group is root's own then
		withAccounts(t, &accountDB{users: []account{{"root", 0, 4243}}, groups: []group{{"root", 4243, nil}, {"crew", 4244, []string{"x"}}, {"shared", 4300, nil}}})
	}
	for _, c := range []struct {
		mode         fs.FileMode
		uid, gid     uint32
		refuse, warn bool
	}{
		{0o664, uint32(me), 4243, false, false},
		{0o660, uint32(me), 4243, false, false},
		{fs.ModeDir | 0o775, uint32(me), 4243, false, false},
		{0o664, uint32(me), 4244, false, true},              // a group with members
		{fs.ModeDir | 0o775, uint32(me), 4244, false, true}, // a group with members
		{0o664, uint32(me), 4300, false, true},              // another account's private group
		{0o664, uint32(me), 4999, false, true},              // an unknown group
		{0o666, uint32(me), 4243, true, false},              // world-writable: refused, private group or not
		{fs.ModeDir | 0o777, uint32(me), 4243, true, false},
		{fs.ModeDir | fs.ModeSticky | 0o777, 0, 0, false, false}, // /tmp
	} {
		r, w := permProblem(fakeInfo{c.mode, c.uid, c.gid}, me, "/p")
		if (r != "") != c.refuse || (w != "") != c.warn {
			t.Errorf("%v uid %d gid %d: refuse %q warn %q", c.mode, c.uid, c.gid, r, w)
		}
		if c.warn && !strings.Contains(w, "run: chmod g-w /p") {
			t.Errorf("no hint: %q", w)
		}
	}
}

// The real account database, on a real file: on macOS the files' group is staff (gid 20), which has members, so
// group-write stays refused there. Elsewhere the result is the predicate's on /etc/passwd and /etc/group;
// KINHERD_EXPECT_UPG=1 (a user made with useradd -U) requires acceptance.
func TestRealAccounts(t *testing.T) {
	old := accounts
	defer func() { accounts = old }()
	accounts = func() (*accountDB, error) { return readAccounts("/etc/passwd", "/etc/group", "/etc/nsswitch.conf") }
	f := writeFile(t, filepath.Join(tempDir(t), "m.gguf"), "weights")
	if err := os.Chmod(f, 0o660); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(f)
	if err != nil {
		t.Fatal(err)
	}
	ok, problem := groupWriteOf(fi, f)
	gid := int(fi.Sys().(*syscall.Stat_t).Gid)
	t.Logf("uid %d gid %d: accepted %v %s", os.Getuid(), gid, ok, problem)
	if runtime.GOOS == "darwin" && gid == 20 && ok {
		t.Fatal("macOS staff accepted as a private group")
	}
	if os.Getenv("KINHERD_EXPECT_UPG") == "1" && !ok {
		t.Fatalf("a user private group refused: %s", problem)
	}
	if ok {
		if err := checkStateDir(filepath.Dir(f)); err != nil {
			t.Fatal(err)
		}
	}
}

// The pin checks and the state directory use the rule: a first-use pin of a model and a binary in a directory
// writable by the owner's private group is taken without a warning; by another group it is refused as before.
func TestVerifyPrivateGroup(t *testing.T) {
	c, bin, pf := pinFixture(t)
	fi, err := os.Stat(c.Model)
	if err != nil {
		t.Fatal(err)
	}
	me, gid := os.Getuid(), int(fi.Sys().(*syscall.Stat_t).Gid)
	for _, p := range []string{c.Model, bin} {
		if err := os.Chmod(p, 0o660); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{filepath.Dir(c.Model), filepath.Dir(bin), filepath.Dir(pf)} {
		if err := os.Chmod(d, 0o770); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, _, err := Verify(c, bin, pf, quiet()); !isRefused(err) || !strings.Contains(err.Error(), "chmod g-w") {
		t.Fatalf("not a private group: %v", err)
	}
	withAccounts(t, &accountDB{users: []account{{"me", me, gid}}, groups: []group{{"me", gid, nil}}})
	if _, _, warns, err := Verify(c, bin, pf, quiet()); err != nil || len(warns) != 0 {
		t.Fatalf("private group: %v %v", warns, err)
	}
	if err := checkStateDir(filepath.Dir(pf)); err != nil {
		t.Fatal(err)
	}
	withAccounts(t, &accountDB{users: []account{{"me", me, gid}}, groups: []group{{"me", gid, []string{"guest"}}}})
	if err := checkStateDir(filepath.Dir(pf)); err == nil || !strings.Contains(err.Error(), "chmod g-w") {
		t.Fatalf("state directory writable by a group with members: %v", err)
	}
}
