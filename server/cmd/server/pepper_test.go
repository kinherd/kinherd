// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/config"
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
			got, err := pepper(config.Config{DataDir: dir})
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
	if got, err := pepper(config.Config{DataDir: dir}); err == nil || !strings.Contains(err.Error(), p) {
		t.Errorf("a folder: %q, %v", got, err)
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "gone"), p); err != nil {
		t.Fatal(err)
	}
	if got, err := pepper(config.Config{DataDir: dir}); err == nil {
		t.Errorf("a link to nothing: %q", got)
	}
}

func TestPepperFileMissing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	first, err := pepper(config.Config{DataDir: dir})
	if err != nil || len(first) != 64 {
		t.Fatalf("first start: %q, %v", first, err)
	}
	p := filepath.Join(dir, "pepper")
	if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("%v, %v", fi, err)
	}
	if again, err := pepper(config.Config{DataDir: dir}); err != nil || again != first {
		t.Errorf("second start: %q, %v, want %q", again, err, first)
	}
	// a configured pepper leaves the file alone
	if v, err := pepper(config.Config{DataDir: dir, KeyPepper: "set"}); err != nil || v != "set" {
		t.Errorf("configured: %q, %v", v, err)
	}
}
