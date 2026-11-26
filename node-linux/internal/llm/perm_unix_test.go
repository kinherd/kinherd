// SPDX-License-Identifier: Apache-2.0

//go:build linux || darwin

package llm

import (
	"io/fs"
	"os"
	"syscall"
	"testing"
	"time"
)

type fakeInfo struct {
	mode fs.FileMode
	uid  uint32
}

func (f fakeInfo) Name() string       { return "x" }
func (f fakeInfo) Size() int64        { return 0 }
func (f fakeInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeInfo) ModTime() time.Time { return time.Time{} }
func (f fakeInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeInfo) Sys() any           { return &syscall.Stat_t{Uid: f.uid} }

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
		r, w := permProblem(fakeInfo{c.mode, c.uid}, me)
		if (r != "") != c.refuse || (w != "") != c.warn {
			t.Errorf("%v uid %d: refuse %q warn %q", c.mode, c.uid, r, w)
		}
	}
}
