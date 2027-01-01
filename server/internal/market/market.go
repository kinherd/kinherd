// SPDX-License-Identifier: Apache-2.0

// Package market holds the marketplace's pure logic: the suggested price of a listing.
package market

import (
	"fmt"
	"math"
	"sort"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/devclass"
)

// The names market.go and access.go of the server still use; they live in devclass.
const (
	ClassNPU         = devclass.ClassNPU
	ClassGPU         = devclass.ClassGPU
	ClassCPU         = devclass.ClassCPU
	DefaultLatencyMS = devclass.DefaultLatencyMS
)

// Option is devclass.Option.
type Option = devclass.Option

// ClassOf is devclass.ClassOf.
func ClassOf(liveBackend, registryBackend string, accelerators []string) string {
	return devclass.ClassOf(liveBackend, registryBackend, accelerators)
}

// BackendClass is devclass.BackendClass.
func BackendClass(s string) string { return devclass.BackendClass(s) }

// Order is devclass.Order.
func Order(pref string, opts []Option) []Option { return devclass.Order(pref, opts) }

// Input is what the hub knows about one (node, model).
type Input struct {
	Model         string
	LatencyMS     float64 // p50
	LatencySource string  // "live" (the hub's EWMA), "registry" (benchmark p50 of this device), "default"
	Class         string
	Others        []credits.Micro // prices of the same model on other enabled market listings
}

// Suggestion is a suggested price with its typical range and how it was computed.
type Suggestion struct {
	Price         credits.Micro  `json:"price"`
	Low           credits.Micro  `json:"low"`
	High          credits.Micro  `json:"high"`
	Cost          credits.Micro  `json:"cost"`   // compute + energy
	Energy        credits.Micro  `json:"energy"` // part of cost
	Median        *credits.Micro `json:"marketMedian"`
	Listings      int            `json:"marketListings"`
	LatencyMS     float64        `json:"latencyMs"`
	LatencySource string         `json:"latencySource"`
	Class         string         `json:"class"`
	Min           credits.Micro  `json:"platformMin"`
	Max           credits.Micro  `json:"platformMax"`
	Explanation   string         `json:"explanation"`
}

func median(v []credits.Micro) credits.Micro {
	s := append([]credits.Micro(nil), v...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

// quantile with linear interpolation (q in 0…1) of a non-empty slice.
func quantile(v []credits.Micro, q float64) credits.Micro {
	s := append([]credits.Micro(nil), v...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	pos := q * float64(len(s)-1)
	lo := int(math.Floor(pos))
	hi := int(math.Ceil(pos))
	f := pos - float64(lo)
	return credits.Micro(math.Round(float64(s[lo]) + f*float64(s[hi]-s[lo])))
}

func clamp(v, lo, hi credits.Micro) credits.Micro { return min(max(v, lo), hi) }

// Suggest prices one request:
//
//	seconds = p50 / 1000
//	compute = seconds × creditsPerSecond × classFactor[class]
//	energy  = watts[class] × seconds / 3 600 000 (kWh) × eurPerKWh × creditsPerEuro
//	cost    = compute + energy
//	price   = cost, or (cost + median of the other market listings) / 2 when there are any
//
// clamped to the platform's min/max for the model. The typical range is the 25th–75th percentile of the other
// listings (widened to include the suggestion) with two or more of them, else half to twice the suggestion.
func Suggest(cfg config.Market, in Input) Suggestion {
	if in.Class == "" {
		in.Class = ClassCPU
	}
	if in.LatencyMS <= 0 {
		in.LatencyMS, in.LatencySource = DefaultLatencyMS, "default"
	}
	lo, hi := cfg.Limits(in.Model)
	min, max := credits.FromFloat(lo), credits.FromFloat(hi)
	sec := in.LatencyMS / 1000
	factor := cfg.ClassFactors[in.Class]
	if factor <= 0 {
		factor = 1
	}
	compute := sec * cfg.CreditsPerSecond * factor
	watts := cfg.Watts[in.Class]
	energy := watts * sec / 3.6e6 * cfg.EurPerKWh * cfg.CreditsPerEuro
	cost := credits.FromFloat(compute + energy)
	sg := Suggestion{Cost: cost, Energy: credits.FromFloat(energy), LatencyMS: in.LatencyMS, LatencySource: in.LatencySource, Class: in.Class,
		Min: min, Max: max, Listings: len(in.Others)}
	price := cost
	expl := fmt.Sprintf("%s p50 (%s) on %s × %.2g → %s compute + %s energy (%.3g W, €%.3g/kWh)", fmtLatency(in.LatencyMS), in.LatencySource,
		in.Class, factor, credits.FromFloat(compute), sg.Energy, watts, cfg.EurPerKWh)
	if len(in.Others) > 0 {
		m := median(in.Others)
		sg.Median = &m
		price = (cost + m) / 2
		expl += fmt.Sprintf("; market median %s over %d listing(s) → (%s + %s) / 2", m, len(in.Others), cost, m)
	}
	sg.Price = clamp(price, min, max)
	if sg.Price != price {
		expl += fmt.Sprintf("; clamped to the platform range %s–%s", min, max)
	}
	if len(in.Others) >= 2 {
		sg.Low, sg.High = quantile(in.Others, 0.25), quantile(in.Others, 0.75)
		sg.Low, sg.High = clamp(sg.Low, min, sg.Price), clamp(sg.High, sg.Price, max)
	} else {
		sg.Low, sg.High = clamp(sg.Price/2, min, max), clamp(sg.Price*2, min, max)
	}
	sg.Explanation = expl + fmt.Sprintf(" = suggested %s, typical %s–%s", sg.Price, sg.Low, sg.High)
	return sg
}

func fmtLatency(ms float64) string {
	if ms >= 1000 {
		return fmt.Sprintf("%.3g s", ms/1000)
	}
	return fmt.Sprintf("%.3g ms", ms)
}
