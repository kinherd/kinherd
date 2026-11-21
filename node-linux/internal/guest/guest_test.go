// SPDX-License-Identifier: Apache-2.0

package guest

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/node-linux/internal/probe"
)

func TestGuardIdleAndPower(t *testing.T) {
	t0 := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	p := DefaultPolicy()
	p.IdleMinutes = 5
	g := NewGuard(p, t0)
	at := func(m float64) time.Time { return t0.Add(time.Duration(m * float64(time.Minute))) }

	// user typed a minute before start: wait until 4 more minutes pass
	d, _ := g.Update(at(0), Sample{Power: "ac", LastInput: at(-1), OtherCPUPercent: 3})
	if d.Serving || !strings.Contains(d.Reason, "user active") || !d.ResumeAt.Equal(at(4)) {
		t.Fatalf("t0: %+v", d)
	}
	d, ch := g.Update(at(4.01), Sample{Power: "ac", LastInput: at(-1), OtherCPUPercent: 3})
	if !d.Serving || !ch {
		t.Fatalf("t4: %+v", d)
	}
	// input: pause at once
	d, ch = g.Update(at(6), Sample{Power: "ac", LastInput: at(6), OtherCPUPercent: 3})
	if d.Serving || !ch {
		t.Fatalf("input: %+v", d)
	}
	// someone else's compile job: quiet period restarts
	g.Update(at(11.5), Sample{Power: "ac", LastInput: at(6), OtherCPUPercent: 80})
	d, _ = g.Update(at(12), Sample{Power: "ac", LastInput: at(6), OtherCPUPercent: 2})
	if d.Serving || !d.ResumeAt.Equal(at(16.5)) {
		t.Fatalf("cpu: %+v", d)
	}
	d, _ = g.Update(at(17), Sample{Power: "ac", LastInput: at(6), OtherCPUPercent: 2})
	if !d.Serving {
		t.Fatalf("t17: %+v", d)
	}
	// unplugged: pause immediately, whatever the idle state
	d, ch = g.Update(at(17.1), Sample{Power: "battery", LastInput: at(6), OtherCPUPercent: 2})
	if d.Serving || !ch || !strings.Contains(d.Reason, "on battery") {
		t.Fatalf("battery: %+v", d)
	}
	// plugged back in: serves again (still idle)
	if d, _ = g.Update(at(17.2), Sample{Power: "ac", LastInput: at(6), OtherCPUPercent: 2}); !d.Serving {
		t.Fatalf("ac again: %+v", d)
	}
	// too hot
	if d, _ = g.Update(at(18), Sample{Power: "ac", LastInput: at(6), OtherCPUPercent: 2, MaxTempC: 95}); d.Serving || !strings.Contains(d.Reason, "hot") {
		t.Fatalf("hot: %+v", d)
	}
}

func TestGuardHeadlessAndDisabled(t *testing.T) {
	t0 := time.Now()
	p := DefaultPolicy()
	g := NewGuard(p, t0)
	if d, _ := g.Update(t0, Sample{Power: "unknown", OtherCPUPercent: -1}); d.Serving || !strings.Contains(d.Reason, "waiting") {
		t.Errorf("headless start: %+v", d)
	}
	if d, _ := g.Update(t0.Add(11*time.Minute), Sample{Power: "unknown", OtherCPUPercent: 1}); !d.Serving {
		t.Errorf("headless after 11 min: %+v", d)
	}
	// idleMinutes 0: no waiting, but a busy CPU still pauses
	p0 := DefaultPolicy()
	p0.IdleMinutes = 0
	g0 := NewGuard(p0, t0)
	if d, _ := g0.Update(t0, Sample{Power: "ac", LastInput: t0, OtherCPUPercent: 2}); !d.Serving {
		t.Errorf("idle 0, quiet: %+v", d)
	}
	if d, ch := g0.Update(t0.Add(2*time.Second), Sample{Power: "ac", OtherCPUPercent: 90}); d.Serving || !ch || !strings.Contains(d.Reason, "CPU busy") {
		t.Errorf("idle 0, busy: %+v", d)
	}
	p.RequireIdle, p.RequireAC = false, false
	g = NewGuard(p, t0)
	if d, _ := g.Update(t0, Sample{Power: "battery", LastInput: t0, OtherCPUPercent: 99}); !d.Serving {
		t.Errorf("policy off: %+v", d)
	}
}

func TestSampler(t *testing.T) {
	files := map[string]string{
		"/proc/interrupts": "           CPU0       CPU1\n  1:        100        200   IO-APIC    1-edge      i8042\n 12:         10          0   IO-APIC   12-edge      i8042\n 16:     999999      88888   IO-APIC   16-fasteoi   xhci_hcd\n",
		"/proc/stat":       "cpu  1000 0 500 8000 100 0 0 0 0 0\ncpu0 1 1 1 1\n",
		"/proc/self/stat":  "4242 (kinherd-node (x)) S 1 4242 4242 0 -1 4194560 100 0 0 0 200 100 0 0 39 19 12 0 1 1 1",
	}
	s := &Sampler{Env: probe.Env{FS: os.DirFS(t.TempDir())},
		ReadFile: func(p string) ([]byte, error) {
			if v, ok := files[p]; ok {
				return []byte(v), nil
			}
			return nil, errors.New("no")
		},
		Loginctl: func() (string, error) { return "IdleHint=yes\nIdleSinceHint=1763467200000000\n", nil }}
	t0 := time.UnixMicro(1763467200000000).Add(20 * time.Minute)
	a := s.Sample(t0)
	if a.OtherCPUPercent != -1 || !a.LastInput.Equal(time.UnixMicro(1763467200000000)) || strings.Join(a.InputSignals, ",") != "logind,interrupts" {
		t.Fatalf("first = %+v", a)
	}
	// 1000 more ticks: 600 busy of which our process used 300 → others 30 %; keyboard IRQ moved
	files["/proc/stat"] = "cpu  1500 0 600 8400 100 0 0 0 0 0\n"
	files["/proc/self/stat"] = "4242 (kinherd-node (x)) S 1 4242 4242 0 -1 4194560 100 0 0 0 400 200 0 0 39 19 12 0 1 1 1"
	files["/proc/interrupts"] = strings.Replace(files["/proc/interrupts"], "100        200", "101        200", 1)
	b := s.Sample(t0.Add(2 * time.Second))
	if b.OtherCPUPercent < 29.9 || b.OtherCPUPercent > 30.1 {
		t.Errorf("other cpu = %v", b.OtherCPUPercent)
	}
	if !b.LastInput.Equal(t0.Add(2 * time.Second)) {
		t.Errorf("keyboard interrupt not seen: %v", b.LastInput)
	}
	// steal time (hypervisor gave the CPU to other VMs) is not load on this machine: 1000 steal ticks, 100 idle
	files["/proc/stat"] = "cpu  1500 0 600 8500 100 0 0 1000 0 0\n"
	files["/proc/self/stat"] = "4242 (kinherd-node (x)) S 1 4242 4242 0 -1 4194560 100 0 0 0 400 200 0 0 39 19 12 0 1 1 1"
	if st := s.Sample(t0.Add(4 * time.Second)); st.OtherCPUPercent != 0 {
		t.Errorf("steal counted as busy: other cpu = %v", st.OtherCPUPercent)
	}
	// USB controller interrupts alone are not input
	files["/proc/interrupts"] = strings.Replace(files["/proc/interrupts"], "999999", "1000000", 1)
	if c := s.Sample(t0.Add(10 * time.Second)); !c.LastInput.Equal(t0.Add(2 * time.Second)) {
		t.Errorf("xhci counted as input: %v", c.LastInput)
	}
}

// The node's helper processes (llama-server) count as its own load, not the user's.
func TestSamplerHelpers(t *testing.T) {
	files := map[string]string{
		"/proc/stat":      "cpu  1000 0 500 8000 100 0 0 0 0 0\n",
		"/proc/self/stat": "1 (kinherd-node) S 1 1 1 0 -1 0 0 0 0 0 100 0 0 0 39 19 1 0 1 1 1",
		"/proc/77/stat":   "77 (llama-server) S 1 1 1 0 -1 0 0 0 0 0 1000 0 0 0 39 19 1 0 1 1 1",
	}
	s := &Sampler{Env: probe.Env{FS: os.DirFS(t.TempDir())}, Helpers: func() []int { return []int{77} },
		ReadFile: func(p string) ([]byte, error) {
			if v, ok := files[p]; ok {
				return []byte(v), nil
			}
			return nil, errors.New("no")
		}}
	s.Sample(time.Now())
	// 1000 ticks, 800 busy: 600 by llama-server, 100 by the node → others 10 %
	files["/proc/stat"] = "cpu  1700 0 600 8200 100 0 0 0 0 0\n"
	files["/proc/self/stat"] = "1 (kinherd-node) S 1 1 1 0 -1 0 0 0 0 0 200 0 0 0 39 19 1 0 1 1 1"
	files["/proc/77/stat"] = "77 (llama-server) S 1 1 1 0 -1 0 0 0 0 0 1600 0 0 0 39 19 1 0 1 1 1"
	if b := s.Sample(time.Now()); b.OtherCPUPercent < 9.9 || b.OtherCPUPercent > 10.1 {
		t.Fatalf("other cpu = %v", b.OtherCPUPercent)
	}
}
