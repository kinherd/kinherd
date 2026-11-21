// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/node-linux/dist"
	"kinherd.dev/hub/node-linux/internal/config"
)

// fakeLaunchd models launchd's job table: bootout takes `lingers` more polls before the job is gone, and a
// bootstrap while the old job is still there fails like the real one (5: Input/output error).
type fakeLaunchd struct {
	loaded, running bool
	lingers         int
	calls           []string
}

func (f *fakeLaunchd) ops() launchdOps {
	return launchdOps{
		run: func(args ...string) error {
			f.calls = append(f.calls, strings.Join(args, " "))
			switch args[0] {
			case "bootout":
				f.running = false
				if f.lingers == 0 {
					f.loaded = false
				}
			case "bootstrap":
				if f.loaded {
					return errors.New("Bootstrap failed: 5: Input/output error")
				}
				f.loaded, f.running = true, true
			case "kickstart":
				if !f.loaded {
					return errors.New("no such job")
				}
				f.running = true
			}
			return nil
		},
		loaded: func(string) bool {
			if f.lingers > 0 && !f.running {
				f.lingers--
				if f.lingers == 0 {
					f.loaded = false
				}
				return true
			}
			return f.loaded
		},
		active: func() bool { return f.running },
		sleep:  func(time.Duration) {},
	}
}

func TestStartLaunchd(t *testing.T) {
	for _, tc := range []struct {
		name             string
		f                fakeLaunchd
		changed, restart bool
		started          bool
		want             string // the launchctl calls, in order
	}{
		{"not loaded", fakeLaunchd{}, false, false, true, "bootstrap gui/501 p"},
		{"running, nothing changed", fakeLaunchd{loaded: true, running: true}, false, false, false, "kickstart gui/501/l"},
		{"loaded, not running", fakeLaunchd{loaded: true}, false, false, true, "kickstart gui/501/l"},
		{"restart, plist unchanged", fakeLaunchd{loaded: true, running: true}, false, true, true, "kickstart -k gui/501/l"},
		{"plist changed", fakeLaunchd{loaded: true, running: true}, true, false, true, "bootout gui/501/l|bootstrap gui/501 p"},
		{"plist changed, bootout returns early", fakeLaunchd{loaded: true, running: true, lingers: 3}, true, true, true, "bootout gui/501/l|bootstrap gui/501 p"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.f
			started, err := startLaunchd("gui/501", "l", "p", tc.changed, tc.restart, f.ops())
			if err != nil || started != tc.started || strings.Join(f.calls, "|") != tc.want || !f.loaded || !f.running {
				t.Fatalf("started=%v err=%v calls=%q loaded=%v running=%v", started, err, f.calls, f.loaded, f.running)
			}
		})
	}
}

func TestStartLaunchdBootstrapKeepsFailing(t *testing.T) {
	n := 0
	_, err := startLaunchd("gui/501", "l", "p", false, false, launchdOps{
		run:    func(args ...string) error { n++; return errors.New("Bootstrap failed: 5: Input/output error") },
		loaded: func(string) bool { return false },
		active: func() bool { return false },
		sleep:  func(time.Duration) {},
	})
	if err == nil || n != 5 || !strings.Contains(err.Error(), "not loaded") {
		t.Fatalf("err=%v after %d tries", err, n)
	}
}

// TestStartLaunchdReal runs startLaunchd against the real launchd with a throwaway agent whose job takes two
// seconds to stop (so bootout returns before it is gone). macOS only, opt-in: AIGW_LAUNCHD_TEST=1.
func TestStartLaunchdReal(t *testing.T) {
	if goruntime.GOOS != "darwin" || os.Getenv("AIGW_LAUNCHD_TEST") != "1" {
		t.Skip("macOS only, set AIGW_LAUNCHD_TEST=1")
	}
	label := "dev.kinherd.node.launchdtest"
	domain := launchdTarget()
	svc := domain + "/" + label
	plist := filepath.Join(t.TempDir(), label+".plist")
	pidFile := filepath.Join(t.TempDir(), "pid")
	write := func(v string) {
		body := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>` + label + `</string>
<key>ProgramArguments</key><array><string>/bin/sh</string><string>-c</string>
<string>echo $$ > ` + pidFile + `; trap 'sleep 2; exit 0' TERM; while :; do sleep 1; done # ` + v + `</string></array>
<key>RunAtLoad</key><true/>
</dict></plist>`
		if err := os.WriteFile(plist, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ops := launchdOps{
		run:    launchctl,
		loaded: func(svc string) bool { return exec.Command("launchctl", "print", svc).Run() == nil },
		active: func() bool {
			out, err := exec.Command("launchctl", "print", svc).Output()
			return err == nil && strings.Contains(string(out), "state = running")
		},
		sleep: time.Sleep,
	}
	t.Cleanup(func() { _ = exec.Command("launchctl", "bootout", svc).Run() })
	pid := func() string {
		for i := 0; i < 50; i++ {
			if b, err := os.ReadFile(pidFile); err == nil && len(b) > 0 {
				return strings.TrimSpace(string(b))
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatal("the job did not start")
		return ""
	}
	step := func(name string, changed, restart, wantStarted, wantNewPID bool) {
		before := ""
		if b, err := os.ReadFile(pidFile); err == nil {
			before = strings.TrimSpace(string(b))
		}
		if wantNewPID {
			_ = os.Remove(pidFile)
		}
		started, err := startLaunchd(domain, label, plist, changed, restart, ops)
		if err != nil || started != wantStarted {
			t.Fatalf("%s: started=%v err=%v", name, started, err)
		}
		got := pid()
		if wantNewPID == (got == before) {
			t.Fatalf("%s: pid %s -> %s", name, before, got)
		}
		if !ops.active() {
			t.Fatalf("%s: not running", name)
		}
	}
	write("v1")
	step("first bootstrap", false, false, true, true)
	step("nothing changed", false, false, false, false)
	step("restart, plist unchanged", false, true, true, true)
	write("v2")
	step("plist changed (slow stop)", true, false, true, true)
	step("plist changed and restart", true, true, true, true)
}

// TestLegacyServices: the service of a release before the rename is found (systemd unit aigw-node.service; on
// macOS a launch agent whose label ends in .aigw-node), and the new one is not mistaken for it.
func TestLegacyServices(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	if got := legacyServices(); len(got) != 0 {
		t.Fatalf("empty home: %v", got)
	}
	var old, cur string
	if goruntime.GOOS == "darwin" {
		dir := filepath.Join(home, "Library", "LaunchAgents")
		old, cur = filepath.Join(dir, "org.example"+dist.LegacyLaunchdSuffix+".plist"), filepath.Join(dir, dist.LaunchdLabel+".plist")
	} else {
		dir := filepath.Join(home, ".config", "systemd", "user")
		old, cur = filepath.Join(dir, config.LegacyServiceName+".service"), unitPath()
	}
	for _, p := range []string{old, cur} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got := legacyServices()
	if len(got) != 1 || got[0].path != old {
		t.Fatalf("legacyServices = %+v, want only %s", got, old)
	}
}
