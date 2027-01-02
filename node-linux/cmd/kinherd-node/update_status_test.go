// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/hub"
	"kinherd.dev/hub/node-linux/internal/trust"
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
	if up, why := newUpdater("freebsd", p, config.Defaults(), creds, quietLog); up != nil || !strings.Contains(why, "no node for freebsd") {
		t.Errorf("freebsd: %v, %q", up, why)
	}
	if up, why := newUpdater("darwin", p, config.Defaults(), creds, quietLog); up == nil || up.Platform != "darwin-"+goruntime.GOARCH {
		t.Errorf("darwin: %v, %q", up, why)
	}
	if _, why := newUpdater("linux", p, config.Defaults(), nil, quietLog); why != "not paired" {
		t.Errorf("not paired: %q", why)
	}
	show := func(off string) string {
		var b bytes.Buffer
		printUpdateStatus(&b, "linux", p, config.Defaults(), creds, off)
		return b.String()
	}
	if got := show("no node for freebsd"); got != "Updates:  off: no node for freebsd\n" {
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

// A Mac does not update itself: status names the newer version and the line that installs it, and no version once it runs.
func TestUpdateStatusMac(t *testing.T) {
	p := pairedHome(t)
	creds, err := config.LoadCredentials(p)
	if err != nil {
		t.Fatal(err)
	}
	show := func(st update.State) string {
		if err := config.WriteJSON(filepath.Join(p.State, "update.json"), st); err != nil {
			t.Fatal(err)
		}
		var b bytes.Buffer
		printUpdateStatus(&b, "darwin", p, config.Defaults(), creds, "")
		return b.String()
	}
	now := time.Now()
	line := "curl -fsSL " + creds.Hub + "/install.sh | sh\n"
	for _, x := range []struct {
		name      string
		st        update.State
		want, not string
	}{
		{"never looked", update.State{}, "`kinherd-node update` looks", "curl"},
		{"newer", update.State{LastCheck: now, Available: "9.9.9", LastResult: "update available: 9.9.9"}, "version 9.9.9 is there. A Mac does not update itself; this line installs it:\n          " + line, "automatic"},
		{"newer, hub away since", update.State{LastCheck: now, Available: "9.9.9", LastResult: "check failed: x"}, line, "check failed"},
		{"installed since", update.State{LastCheck: now, Available: Version, LastResult: "update available: " + Version}, "no newer version", "curl"},
		{"hub away", update.State{LastCheck: now, LastResult: "check failed: x"}, "check failed: x", "no newer"},
	} {
		if got := show(x.st); !strings.Contains(got, x.want) || strings.Contains(got, x.not) {
			t.Errorf("%s:\n%s", x.name, got)
		}
	}
	// only a Mac without a service is told to start the node again by hand
	newer := update.State{LastCheck: now, Available: "9.9.9"}
	byHand := "No service starts the node here"
	if got := show(newer); !strings.Contains(got, line+"          "+byHand) || !strings.Contains(got, "such as: kinherd-node run --always\n") {
		t.Errorf("no service:\n%s", got)
	}
	if err := os.MkdirAll(filepath.Dir(unitPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unitPath(), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := show(newer); !strings.Contains(got, line) || strings.Contains(got, byHand) {
		t.Errorf("with a service:\n%s", got)
	}
	creds.Pin.CertSHA256 = strings.Repeat("ab", 32)
	if got := show(newer); !strings.Contains(got, "only on a network you trust") {
		t.Errorf("a hub with its own certificate:\n%s", got)
	}
	var b bytes.Buffer
	if printUpdateStatus(&b, "darwin", p, config.Defaults(), nil, ""); b.Len() != 0 {
		t.Errorf("not paired: %q", b.String())
	}
}

// The line comes from the hub's public address, or from its own network address with the certificate pinned.
func TestInstallLine(t *testing.T) {
	cert := strings.Repeat("ab", 32)
	lan := "https://192.168.1.10:8443"
	for want, x := range map[string]struct {
		c       config.Credentials
		channel string
	}{
		"curl -fsSL https://ai.example.org/install.sh | sh":                   {config.Credentials{Hub: "https://ai.example.org/"}, "stable"},
		"curl -fsSL 'https://ai.example.org/install.sh?channel=beta' | sh":    {config.Credentials{Hub: "https://ai.example.org"}, "beta"},
		"curl -fsSL https://hub.example.org/install.sh | sh":                  {config.Credentials{Hub: lan, Pin: hub.Pin{Pair: lan, Link: "https://hub.example.org"}}, "stable"}, // found on the LAN
		"curl -fsSLk " + lan + "/install.sh | sh -s -- --cert-sha256 " + cert: {config.Credentials{Hub: lan, Pin: hub.Pin{Pair: lan, Link: lan, CertSHA256: cert}}, "stable"},
	} {
		if got := installLine(&x.c, x.channel); got != want {
			t.Errorf("%s\nwant %s", got, want)
		}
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
		printUpdateStatus(&b, "linux", p, config.Defaults(), nil, "")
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

// A running Mac node looks for a newer version by itself, so that status can name it.
func TestWatchReleases(t *testing.T) {
	p := pairedHome(t)
	up := &update.Updater{StateDir: p.State, Version: Version, Log: slog.New(slog.DiscardHandler), Keys: func() *trust.Keyring { return nil }}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { watchReleases(ctx, up, 0, time.Hour, up.Log); close(done) }()
	for end := time.Now().Add(10 * time.Second); update.LoadState(p.State).LastCheck.IsZero(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("never looked")
		}
	}
	stop()
	<-done
}
