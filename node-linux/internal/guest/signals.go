// SPDX-License-Identifier: Apache-2.0

package guest

import (
	"context"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"kinherd.dev/hub/node-linux/internal/probe"
)

// Sampler reads the live signals. Everything works unprivileged:
//   - power and temperature from /sys (as the probe);
//   - user input from systemd-logind's IdleHint/IdleSinceHint for this user (set by GNOME, KDE and other
//     desktops after their own idle delay, and derived from TTY activity for text sessions), and from the
//     counters of keyboard/touchpad/mouse interrupt lines in /proc/interrupts (i8042, i2c-hid, …);
//   - on macOS user input from the HID system's idle time (ioreg); CPU use by other processes is not read there;
//   - CPU use by other processes from /proc/stat minus this process's own time (/proc/self/stat) and that of
//     its helper processes (Helpers: llama-server), so the jobs the node runs never count as "the user is busy".
type Sampler struct {
	Env probe.Env
	// ReadFile, Power, Loginctl and HIDIdle are replaceable for tests. Without one of the last three nobody asks for
	// that signal. HIDIdle is nil except on macOS.
	ReadFile func(string) ([]byte, error)
	Power    func() string
	Loginctl func() (string, error)
	HIDIdle  func() (string, error)
	// Helpers, if set, lists the PIDs of processes the node runs for its jobs (llama-server); their CPU time counts
	// as the node's own.
	Helpers func() []int

	prevTotal, prevIdle, prevSelf uint64
	prevHelper                    map[int]uint64
	prevIRQ                       map[string]uint64
	lastIRQ                       time.Time
}

// NewSampler samples the running system.
func NewSampler(env probe.Env) *Sampler {
	s := &Sampler{Env: env, ReadFile: os.ReadFile,
		Power: func() string { return probe.PowerNow(env).Source },
		Loginctl: func() (string, error) {
			return output(3*time.Second, "loginctl", "show-user", strconv.Itoa(os.Getuid()), "--property=IdleHint", "--property=IdleSinceHint")
		}}
	if env.GOOS == "darwin" {
		s.HIDIdle = func() (string, error) {
			return output(hidLimit, "ioreg", "-c", "IOHIDSystem", "-r", "-k", "HIDIdleTime", "-d", "1")
		}
	}
	return s
}

// hidLimit is how long ioreg may take; a variable for the tests.
var hidLimit = time.Second

// output is what a helper tool prints within limit.
func output(limit time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).Output()
	return string(out), err
}

// hidIdle matches the nanoseconds since the last keyboard, mouse or trackpad input in ioreg's output.
var hidIdle = regexp.MustCompile(`"HIDIdleTime" = (\d+)`)

// inputIRQ matches /proc/interrupts lines of human input devices.
var inputIRQ = regexp.MustCompile(`(?i)\b(i8042|keyboard|mouse|touchpad|trackpad|hid|elan|syna|alps|wacom)`)

// Sample takes one observation at now.
func (s *Sampler) Sample(now time.Time) Sample {
	out := Sample{Power: "unknown", MaxTempC: probe.ThermalNow(s.Env).MaxTempC, OtherCPUPercent: -1}
	if s.Power != nil {
		out.Power = s.Power()
	}

	// logind
	if s.Loginctl != nil {
		if txt, err := s.Loginctl(); err == nil {
			props := map[string]string{}
			for _, l := range strings.Split(txt, "\n") {
				if k, v, ok := strings.Cut(strings.TrimSpace(l), "="); ok {
					props[k] = v
				}
			}
			if hint, ok := props["IdleHint"]; ok {
				out.InputSignals = append(out.InputSignals, "logind")
				if hint == "yes" {
					if us, err := strconv.ParseInt(props["IdleSinceHint"], 10, 64); err == nil && us > 0 {
						out.LastInput = time.UnixMicro(us)
					} else {
						out.LastInput = now.Add(-time.Hour)
					}
				} else {
					out.LastInput = now // not idle (yet) in the desktop's view
				}
			}
		}
	}

	// macOS HID idle time
	if s.HIDIdle != nil {
		if txt, err := s.HIDIdle(); err == nil {
			if m := hidIdle.FindStringSubmatch(txt); m != nil {
				if ns, err := strconv.ParseInt(m[1], 10, 64); err == nil {
					out.InputSignals = append(out.InputSignals, "hid")
					out.LastInput = now.Add(-time.Duration(ns))
				}
			}
		}
	}

	// input interrupts
	if b, err := s.ReadFile("/proc/interrupts"); err == nil {
		cur := map[string]uint64{}
		for _, line := range strings.Split(string(b), "\n") {
			if !inputIRQ.MatchString(line) {
				continue
			}
			f := strings.Fields(line)
			if len(f) < 2 {
				continue
			}
			var sum uint64
			for _, x := range f[1:] {
				n, err := strconv.ParseUint(x, 10, 64)
				if err != nil {
					break
				}
				sum += n
			}
			cur[f[0]] = sum
		}
		if len(cur) > 0 {
			out.InputSignals = append(out.InputSignals, "interrupts")
			if s.prevIRQ != nil {
				for k, v := range cur {
					if v != s.prevIRQ[k] {
						s.lastIRQ = now
					}
				}
			}
			s.prevIRQ = cur
			if !s.lastIRQ.IsZero() && s.lastIRQ.After(out.LastInput) {
				out.LastInput = s.lastIRQ
			}
		}
	}

	// CPU use of other processes
	if b, err := s.ReadFile("/proc/stat"); err == nil {
		line, _, _ := strings.Cut(string(b), "\n")
		f := strings.Fields(line)
		if len(f) > 5 && f[0] == "cpu" {
			var total, idle uint64
			for i, x := range f[1:] {
				n, _ := strconv.ParseUint(x, 10, 64)
				// user nice system idle iowait irq softirq (guest is inside user). steal (index 7) is left out: it is
				// time the hypervisor gave to other VMs, not use of this machine, and counting it as "busy" kept a
				// node in a loaded VM paused for minutes after the real load ended.
				if i < 7 {
					total += n
				}
				if i == 3 || i == 4 {
					idle += n
				}
			}
			self := s.selfTicks()
			helpers := s.helperTicks()
			if s.prevTotal > 0 && total > s.prevTotal {
				dt := float64(total - s.prevTotal)
				busy := dt - float64(idle-s.prevIdle)
				own := float64(self - s.prevSelf)
				if self < s.prevSelf {
					own = 0
				}
				for pid, t := range helpers {
					if prev, ok := s.prevHelper[pid]; ok && t >= prev {
						own += float64(t - prev)
					} else if !ok {
						own += float64(t) // started since the last sample
					}
				}
				out.OtherCPUPercent = max(0, (busy-own)/dt*100)
			}
			s.prevHelper = helpers
			s.prevTotal, s.prevIdle, s.prevSelf = total, idle, self
		}
	}
	return out
}

// helperTicks are the CPU ticks of each helper process.
func (s *Sampler) helperTicks() map[int]uint64 {
	if s.Helpers == nil {
		return nil
	}
	out := map[int]uint64{}
	for _, pid := range s.Helpers() {
		if pid > 0 {
			out[pid] = s.statTicks("/proc/" + strconv.Itoa(pid) + "/stat")
		}
	}
	return out
}

// selfTicks is this process's utime + stime (all threads, including the runtime's C threads).
func (s *Sampler) selfTicks() uint64 { return s.statTicks("/proc/self/stat") }

// statTicks is utime + stime of a /proc/<pid>/stat file (0 when unreadable).
func (s *Sampler) statTicks(path string) uint64 {
	b, err := s.ReadFile(path)
	if err != nil {
		return 0
	}
	str := string(b)
	i := strings.LastIndexByte(str, ')')
	if i < 0 {
		return 0
	}
	f := strings.Fields(str[i+1:])
	if len(f) < 13 {
		return 0
	}
	u, _ := strconv.ParseUint(f[11], 10, 64) // field 14 utime (after pid and comm, index 11)
	st, _ := strconv.ParseUint(f[12], 10, 64)
	return u + st
}
