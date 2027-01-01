// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/update"
)

// status says why this install does not update itself, and which versions are blocked.
func TestUpdateStatus(t *testing.T) {
	p := pairedHome(t)
	creds, err := config.LoadCredentials(p)
	if err != nil {
		t.Fatal(err)
	}
	quietLog := slog.New(slog.DiscardHandler)
	if up, why := newUpdater("darwin", p, config.Defaults(), creds, quietLog); up != nil || !strings.Contains(why, "no node for darwin") {
		t.Errorf("darwin: %v, %q", up, why)
	}
	if _, why := newUpdater("linux", p, config.Defaults(), nil, quietLog); why != "not paired" {
		t.Errorf("not paired: %q", why)
	}
	show := func(off string) string {
		var b bytes.Buffer
		printUpdateStatus(&b, p, config.Defaults(), off)
		return b.String()
	}
	if got := show("no node for darwin"); got != "Updates:  off: no node for darwin\n" {
		t.Errorf("off: %q", got)
	}
	st := update.State{Bad: map[string]string{"0.3.1": "did not start", "0.3.2": "by hand"}, LastResult: "rolled back 0.3.2 to 0.3.0: by hand"}
	if err := config.WriteJSON(filepath.Join(p.State, "update.json"), st); err != nil {
		t.Fatal(err)
	}
	if got := show(""); !strings.Contains(got, "not installed again: 0.3.1 (did not start)") || strings.Contains(got, "again: 0.3.2") {
		t.Errorf("blocked:\n%s", got)
	}
}

// After a rollback and a new install of the same version by hand, status does not call the version that runs blocked.
func TestUpdateStatusInstalledAgain(t *testing.T) {
	p := pairedHome(t)
	up := &update.Updater{StateDir: p.State, Exe: filepath.Join(t.TempDir(), "kinherd-node"), Version: "0.3.8", Log: slog.New(slog.DiscardHandler)}
	if err := os.WriteFile(up.Exe+".prev", []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	st := update.State{Bad: map[string]string{"0.3.6": "did not start"}, Installed: &update.Installed{Version: "0.3.8", Previous: "0.3.7", Healthy: true}}
	if err := config.WriteJSON(filepath.Join(p.State, "update.json"), st); err != nil {
		t.Fatal(err)
	}
	if err := rollback(&bytes.Buffer{}, up, nil); err != nil {
		t.Fatal(err)
	}
	show := func() string {
		var b bytes.Buffer
		printUpdateStatus(&b, p, config.Defaults(), "")
		return b.String()
	}
	older := *up
	older.Version = "0.3.7"
	for _, x := range []struct {
		u    *update.Updater
		want string
	}{{&older, "rolled back 0.3.8 to 0.3.7"}, {up, "running 0.3.8\n"}} {
		if rolled, err := x.u.Started(); rolled || err != nil {
			t.Fatalf("%s started: %v %v", x.u.Version, rolled, err)
		}
		if got := show(); !strings.Contains(got, x.want) {
			t.Errorf("%s runs:\n%s", x.u.Version, got)
		}
	}
	if bad := update.LoadState(p.State).Blocked(); len(bad) != 1 || bad[0] != "0.3.6" {
		t.Errorf("blocked: %v", bad)
	}
}

// update --rollback puts the kept binary back and restarts the service when it runs.
func TestUpdateRollback(t *testing.T) {
	dir := t.TempDir()
	up := &update.Updater{StateDir: filepath.Join(dir, "state"), Exe: filepath.Join(dir, "kinherd-node"), Version: "0.3.2", Log: slog.New(slog.DiscardHandler)}
	var b bytes.Buffer
	restarts, restartErr := 0, errors.New("no service manager")
	restart := func() error { restarts++; return restartErr }
	if err := rollback(&b, up, restart); err == nil || restarts != 0 {
		t.Errorf("nothing installed: %v, %d restarts", err, restarts)
	}
	for _, r := range []func() error{restart, nil} {
		for name, content := range map[string]string{up.Exe: "new", up.Exe + ".prev": "old"} {
			if err := os.WriteFile(name, []byte(content), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := config.WriteJSON(filepath.Join(up.StateDir, "update.json"), update.State{Installed: &update.Installed{Version: "0.3.2", Previous: "0.3.1"}}); err != nil {
			t.Fatal(err)
		}
		b.Reset()
		err := rollback(&b, up, r)
		if r != nil && (err != restartErr || restarts != 1) || r == nil && err != nil {
			t.Errorf("rollback: %v, %d restarts", err, restarts)
		}
		if got, _ := os.ReadFile(up.Exe); string(got) != "old" {
			t.Errorf("binary %q", got)
		}
		if strings.Contains(b.String(), "--unblock") { // the binary now in place may be too old to have it
			t.Errorf("names a flag of the newer version: %q", b.String())
		}
		if !strings.Contains(b.String(), "Back to 0.3.1; 0.3.2 is not installed again by itself. To get it back, run the hub's install.sh") || strings.Contains(b.String(), "until you restart it") != (r == nil) {
			t.Errorf("says %q", b.String())
		}
	}
}
