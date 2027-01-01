// SPDX-License-Identifier: Apache-2.0

package guest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/node-linux/internal/probe"
)

// macSampler samples a Mac whose ioreg is the shell script body ("": no ioreg).
func macSampler(t *testing.T, body string) *Sampler {
	t.Helper()
	bin := t.TempDir()
	if body != "" {
		if err := os.WriteFile(filepath.Join(bin, "ioreg"), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	s := NewSampler(probe.Env{GOOS: "darwin", FS: os.DirFS(bin)})
	s.ReadFile = func(string) ([]byte, error) { return nil, os.ErrNotExist } // no /proc
	return s
}

const ioregOut = `echo '+-o IOHIDSystem  <class IOHIDSystem, id 0x1000007d5, registered>
    {
      "HIDParameters" = {"HIDClickTime"=500000000}
      "HIDIdleTime" = NS
    }'`

func TestMacIdleTime(t *testing.T) {
	now := time.Now()
	out := func(ns string) string { return strings.Replace(ioregOut, "NS", ns, 1) }
	for name, c := range map[string]struct {
		ioreg   string
		signal  bool
		serving bool
		reason  string
	}{
		"in use":   {out("1500000000"), true, false, "user active"},
		"idle":     {out("3600000000000"), true, true, "serving"},
		"missing":  {"", false, false, "waiting for the machine to stay idle"},
		"fails":    {out("3600000000000") + "; exit 1", false, false, "waiting for the machine to stay idle"},
		"no value": {"echo '{}'", false, false, "waiting for the machine to stay idle"},
		"hanging":  {"exec /bin/sleep 30", false, false, "waiting for the machine to stay idle"},
	} {
		t.Run(name, func(t *testing.T) {
			if name != "hanging" { // a busy machine may need longer than the real limit to start a new script
				defer func(l time.Duration) { hidLimit = l }(hidLimit)
				hidLimit = 30 * time.Second
			}
			s := macSampler(t, c.ioreg)
			start := time.Now()
			smp := s.Sample(now)
			if d := time.Since(start); name == "hanging" && d > 5*time.Second {
				t.Fatalf("one sample took %s", d)
			}
			if got := strings.Join(smp.InputSignals, ",") == "hid"; got != c.signal || smp.LastInput.IsZero() == c.signal {
				t.Fatalf("sample %+v", smp)
			}
			if d, _ := NewGuard(DefaultPolicy(), now).Update(now, smp); d.Serving != c.serving || !strings.Contains(d.Reason, c.reason) {
				t.Fatalf("decision %+v", d)
			}
		})
	}
}

// A Mac that serves pauses at the next input.
func TestMacPausesOnInput(t *testing.T) {
	now := time.Now()
	s := &Sampler{Env: probe.Env{FS: os.DirFS(t.TempDir())}, ReadFile: func(string) ([]byte, error) { return nil, os.ErrNotExist }}
	g := NewGuard(DefaultPolicy(), now)
	s.HIDIdle = func() (string, error) { return `"HIDIdleTime" = 900000000000`, nil }
	if d, _ := g.Update(now, s.Sample(now)); !d.Serving {
		t.Fatalf("idle for 15 min: %+v", d)
	}
	now = now.Add(2 * time.Second)
	s.HIDIdle = func() (string, error) { return `"HIDIdleTime" = 100000000`, nil }
	if d, changed := g.Update(now, s.Sample(now)); d.Serving || !changed || !strings.Contains(d.Reason, "user active") {
		t.Fatalf("after input: %+v", d)
	}
}

// Only a system that never shows other programs' CPU use says so, and only when the policy asks for an idle machine.
func TestCPUHidden(t *testing.T) {
	t0 := time.Now()
	hidden := func(p Policy, second float64) bool {
		g := NewGuard(p, t0)
		if d, _ := g.Update(t0, Sample{Power: "ac", OtherCPUPercent: -1}); d.CPUHidden {
			t.Error("said after the first sample, which never has a rate")
		}
		d, _ := g.Update(t0.Add(2*time.Second), Sample{Power: "ac", OtherCPUPercent: second})
		return d.CPUHidden
	}
	always := DefaultPolicy()
	always.RequireIdle = false
	if !hidden(DefaultPolicy(), -1) || hidden(DefaultPolicy(), 3) || hidden(always, -1) {
		t.Fatal("CPUHidden")
	}
}
