// SPDX-License-Identifier: Apache-2.0

// Package guest makes the node a good guest on someone's own machine: it serves only on mains power and while
// the user is away (no input and no CPU load from other processes for a while), pauses at once otherwise, and runs
// at the lowest CPU and I/O priority.
package guest

import (
	"fmt"
	"strings"
	"time"
)

// Policy is configurable (config.json "policy").
type Policy struct {
	RequireAC bool `json:"requireAC"` // pause on battery
	// RequireIdle: serve only after IdleMinutes without user input and without other processes using more than
	// MaxOtherCPUPercent of the CPUs.
	RequireIdle        bool    `json:"requireIdle"`
	IdleMinutes        float64 `json:"idleMinutes"`
	MaxOtherCPUPercent float64 `json:"maxOtherCpuPercent"`
	// MaxTempC pauses while any thermal zone is at or above it (0 = off).
	MaxTempC float64 `json:"maxTempC"`
	// CheckSeconds is the sampling period.
	CheckSeconds float64 `json:"checkSeconds"`
}

// DefaultPolicy: AC only, 10 idle minutes, other processes under 25 % CPU, pause at 90 °C, check every 2 s.
func DefaultPolicy() Policy {
	return Policy{RequireAC: true, RequireIdle: true, IdleMinutes: 10, MaxOtherCPUPercent: 25, MaxTempC: 90, CheckSeconds: 2}
}

// Sample is one observation.
type Sample struct {
	Power string // "ac" | "battery" | "unknown"
	// LastInput is the most recent user activity any signal saw; zero = no signal available (headless).
	LastInput time.Time
	// InputSignals names the signals that were available ("logind", "interrupts", "hid").
	InputSignals []string
	// OtherCPUPercent is the CPU use of all other processes over the last period (0–100 of all CPUs); < 0 unknown.
	OtherCPUPercent float64
	MaxTempC        float64
}

// Decision is the guard's state.
type Decision struct {
	Serving  bool      `json:"serving"`
	Reason   string    `json:"reason"`            // why paused, or "serving"
	QuietAt  time.Time `json:"quietSince"`        // start of the current quiet period
	Since    time.Time `json:"since"`             // when Serving last changed
	ResumeAt time.Time `json:"resumeAt,omitzero"` // earliest resume if nothing changes
	// CPUHidden: the policy asks for an idle machine, but the CPU use of other processes cannot be read here.
	CPUHidden bool `json:"cpuHidden,omitempty"`
}

// Guard turns samples into serve / pause decisions.
type Guard struct {
	P       Policy
	start   time.Time
	quiet   time.Time // start of the current quiet period
	dec     Decision
	started bool
}

// NewGuard starts a guard at now (the first quiet period starts now unless a signal reports older inactivity).
func NewGuard(p Policy, now time.Time) *Guard {
	return &Guard{P: p, start: now, quiet: now, dec: Decision{Reason: "starting", Since: now}}
}

// Update applies one sample and returns the decision; changed reports a serve/pause transition.
func (g *Guard) Update(now time.Time, s Sample) (d Decision, changed bool) {
	reasons := []string{}
	if g.P.RequireAC && s.Power == "battery" {
		reasons = append(reasons, "on battery")
	}
	if g.P.MaxTempC > 0 && s.MaxTempC >= g.P.MaxTempC {
		reasons = append(reasons, fmt.Sprintf("hot (%.0f °C)", s.MaxTempC))
	}
	if g.P.RequireIdle {
		// the quiet period restarts at the last user input, and whenever other processes load the CPU
		if !s.LastInput.IsZero() && s.LastInput.After(g.quiet) {
			g.quiet = s.LastInput
		}
		if !g.started && !s.LastInput.IsZero() && s.LastInput.Before(g.quiet) {
			g.quiet = s.LastInput // already idle before the node started
		}
		g.dec.CPUHidden = g.started && s.OtherCPUPercent < 0 // the first sample never has a rate
		busy := s.OtherCPUPercent > g.P.MaxOtherCPUPercent
		if busy {
			g.quiet = now
		}
		need := time.Duration(g.P.IdleMinutes * float64(time.Minute))
		// a busy CPU pauses at once, even with idleMinutes 0
		if q := now.Sub(g.quiet); busy || q < need {
			why := "user active"
			if s.OtherCPUPercent > g.P.MaxOtherCPUPercent {
				why = fmt.Sprintf("CPU busy (%.0f %% by other processes)", s.OtherCPUPercent)
			} else if s.LastInput.IsZero() {
				why = "waiting for the machine to stay idle"
			}
			if need > 0 {
				why += fmt.Sprintf("; serving after %s idle", need.Round(time.Second))
			}
			reasons = append(reasons, why)
			g.dec.ResumeAt = g.quiet.Add(need)
		} else {
			g.dec.ResumeAt = time.Time{}
		}
	}
	g.started = true
	serving := len(reasons) == 0
	changed = serving != g.dec.Serving
	if changed {
		g.dec.Since = now
	}
	g.dec.Serving, g.dec.QuietAt = serving, g.quiet
	if serving {
		g.dec.Reason = "serving"
		g.dec.ResumeAt = time.Time{}
	} else {
		g.dec.Reason = strings.Join(reasons, "; ")
		if g.P.RequireAC && s.Power == "battery" {
			g.dec.ResumeAt = time.Time{} // not predictable
		}
	}
	return g.dec, changed
}
