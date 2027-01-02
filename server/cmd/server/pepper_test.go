// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/store"
)

// Only a missing pepper file gets a new pepper. One that is there is used or stops the start; it is never written.
func TestPepperFile(t *testing.T) {
	good := strings.Repeat("0123456789abcdef", 4)
	for _, c := range []struct {
		name, content string
		mode          os.FileMode
		want          string // the pepper, or "" for an error
		says          string
	}{
		{"the hub's own", good + "\n", 0o600, good, ""},
		{"written by hand, 32 characters", good[:32], 0o600, good[:32], ""},
		{"short", good[:31] + "\n", 0o600, "", "31 characters"},
		{"cut short", good[:7], 0o600, "", "7 characters"},
		{"empty", "", 0o600, "", "0 characters"},
		{"only white space", strings.Repeat(" ", 64) + "\n", 0o600, "", "0 characters"},
		{"zero bytes", strings.Repeat("\x00", 65), 0o600, "", "0 characters"},
		{"not readable", good + "\n", 0, "", "permission denied"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.mode == 0 && os.Geteuid() == 0 {
				t.Skip("root reads every file")
			}
			dir := t.TempDir()
			p := filepath.Join(dir, "pepper")
			if err := os.WriteFile(p, []byte(c.content), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(p, c.mode); err != nil {
				t.Fatal(err)
			}
			got, err := pepper(config.Config{DataDir: dir}, nil)
			if got != c.want || (err == nil) != (c.want != "") {
				t.Errorf("pepper %q, err %v; want %q", got, err, c.want)
			}
			if err != nil && (!strings.Contains(err.Error(), p) || !strings.Contains(err.Error(), c.says)) {
				t.Errorf("error %q does not name %s and %q", err, p, c.says)
			}
			_ = os.Chmod(p, 0o600)
			if b, err := os.ReadFile(p); err != nil || !bytes.Equal(b, []byte(c.content)) {
				t.Errorf("the file was changed: %q, %v", b, err)
			}
		})
	}
}

func TestPepperFileIsAFolderOrALinkToNothing(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "pepper")
	if err := os.Mkdir(p, 0o700); err != nil {
		t.Fatal(err)
	}
	if got, err := pepper(config.Config{DataDir: dir}, nil); err == nil || !strings.Contains(err.Error(), p) {
		t.Errorf("a folder: %q, %v", got, err)
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "gone"), p); err != nil {
		t.Fatal(err)
	}
	if got, err := pepper(config.Config{DataDir: dir}, testStore(t, dir)); err == nil {
		t.Errorf("a link to nothing: %q", got)
	}
}

func testStore(t *testing.T, dir string) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(dir, "hub.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestPepperFileMissing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	st := testStore(t, dir)
	first, err := pepper(config.Config{DataDir: dir}, st)
	if err != nil || len(first) != 64 {
		t.Fatalf("first start: %q, %v", first, err)
	}
	p := filepath.Join(dir, "pepper")
	if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("%v, %v", fi, err)
	}
	if again, err := pepper(config.Config{DataDir: dir}, st); err != nil || again != first {
		t.Errorf("second start: %q, %v, want %q", again, err, first)
	}
	// a configured pepper leaves the file alone
	if v, err := pepper(config.Config{DataDir: dir, KeyPepper: "set"}, st); err != nil || v != "set" {
		t.Errorf("configured: %q, %v", v, err)
	}
}

// A hub that holds keys does not start without the pepper they were made with, and says how to go on. Keys that are all
// revoked need none.
func TestPepperFileMissingWithKeys(t *testing.T) {
	dir := t.TempDir()
	p, cfg := filepath.Join(dir, "pepper"), config.Config{DataDir: dir}
	st := testStore(t, dir)
	first, err := pepper(cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	k, _, err := st.CreateKey(first, store.NewKey{Name: "app"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(p, p+".away"); err != nil {
		t.Fatal(err)
	}
	err = run(cfg) // the whole start: it would listen and not come back
	if err == nil {
		t.Fatal("the hub started")
	}
	for _, want := range []string{p + " is missing", filepath.Join(dir, "hub.db"), "backup", "AIGW_KEY_PEPPER", "A new hub starts with an empty data directory", "openssl rand -hex 32"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q does not say %q", err, want)
		}
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Errorf("a pepper file was made: %v", err)
	}
	if v, err := pepper(config.Config{DataDir: dir, KeyPepper: "set"}, st); err != nil || v != "set" {
		t.Errorf("configured: %q, %v", v, err)
	}
	if err := os.Rename(p+".away", p); err != nil {
		t.Fatal(err)
	}
	if v, err := pepper(cfg, st); err != nil || v != first {
		t.Errorf("put back: %q, %v, want %q", v, err, first)
	}
	own := strings.Repeat("0123456789abcdef", 4)
	if err := os.WriteFile(p, []byte(own+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if v, err := pepper(cfg, st); err != nil || v != own {
		t.Errorf("a new one written by hand: %q, %v", v, err)
	}
	if err := st.RevokeKey(k.ID); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if v, err := pepper(cfg, st); err != nil || len(v) != 64 {
		t.Errorf("only revoked keys: %q, %v", v, err)
	}
}

// A database that cannot be asked does not count as one without keys.
func TestPepperFileMissingAndUnreadableKeys(t *testing.T) {
	dir := t.TempDir()
	st := testStore(t, dir)
	if _, err := st.DB().Exec(`DROP TABLE keys`); err != nil {
		t.Fatal(err)
	}
	if v, err := pepper(config.Config{DataDir: dir}, st); err == nil {
		t.Errorf("a pepper %q was made", v)
	}
	if _, err := os.Stat(filepath.Join(dir, "pepper")); !os.IsNotExist(err) {
		t.Errorf("a pepper file was made: %v", err)
	}
}
