// SPDX-License-Identifier: Apache-2.0

// Package market holds the marketplace's pure logic (docs/MARKETPLACE.md): the suggested price of a listing and
// the order in which a buyer's routing preference tries the eligible listings.
package market

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/credits"
)

// Device classes, cheapest to run first.
const (
	ClassNPU = "npu"
	ClassGPU = "gpu"
	ClassCPU = "cpu"
)

// ClassOf picks the device class a model runs on, from the most specific evidence first: the model's live backend
// on the node (e.g. "nnapi:mtk-mdla_shim", "litert-gpu", "interpreter-xnnpack"; empty while it is not loaded),
// then the backend of the registry's benchmark result for that device, then the device's accelerators list (its
// first recognised entry: devices list their preferred accelerator first). Unknown → cpu.
func ClassOf(liveBackend, registryBackend string, accelerators []string) string {
	if c := BackendClass(liveBackend); c != "" {
		return c
	}
	if c := BackendClass(registryBackend); c != "" {
		return c
	}
	for _, a := range accelerators {
		if c := BackendClass(a); c != "" {
			return c
		}
	}
	return ClassCPU
}

// BackendClass maps one backend (or accelerator) name to a device class, "" when it says nothing:
//
//	nnapi:<device>                 → npu (the NNAPI accelerator), except nnapi:nnapi-reference / a cpu or gpu device
//	*gpu*, opencl, vulkan, metal, cuda → gpu   (litert-gpu, tflite-gpu, gpu-delegate)
//	cpu, xnnpack, interpreter      → cpu   (interpreter-xnnpack, onnx-cpu)
//	npu, nnapi, dsp, hexagon, tpu, ane, neural, mdla, apu → npu
//
// Names are split into words at any non-alphanumeric character, so "ane" only matches the word.
func BackendClass(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return ""
	}
	if dev, ok := strings.CutPrefix(s, "nnapi:"); ok {
		switch c := wordsClass(dev); {
		case strings.Contains(dev, "reference"):
			return ClassCPU // the CPU reference implementation
		case c == ClassGPU || c == ClassCPU:
			return c
		}
		return ClassNPU
	}
	return wordsClass(s)
}

func wordsClass(s string) string {
	words := strings.FieldsFunc(s, func(r rune) bool { return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9') })
	has := func(set ...string) bool {
		for _, w := range words {
			for _, x := range set {
				if w == x || ((len(x) > 3 || x == "gpu") && strings.Contains(w, x)) {
					return true
				}
			}
		}
		return false
	}
	switch {
	case has("gpu", "opencl", "vulkan", "metal", "cuda", "mali", "adreno"):
		return ClassGPU
	case has("npu", "nnapi", "dsp", "hexagon", "tpu", "edgetpu", "ane", "neural", "mdla", "apu", "qnn"):
		return ClassNPU
	case has("cpu", "xnnpack", "interpreter", "reference"):
		return ClassCPU
	}
	return ""
}

// DefaultLatencyMS is assumed when neither the node nor the registry has measured the model.
const DefaultLatencyMS = 500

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

// Option is one eligible listing for a buyer.
type Option struct {
	Node      string
	Quote     credits.Micro // what the buyer pays at most per request (0 = free: own node)
	LatencyMS float64       // live or registry p50; 0 = unknown
	Rank      int           // the hub's own ranking (loaded first, lowest EWMA, fewest in flight)
}

// Order sorts options for a routing preference:
//
//   - fastest: the hub's ranking (loaded first, lowest live latency, fewest in flight);
//   - cheapest: lowest quote, ties in the hub's ranking;
//   - balanced (default): lowest (latency / slowest latency) × ((quote + ε) / (highest quote + ε)), with ε = 1
//     micro-credit and unknown latencies taken as the median known one; when every quote is equal this is the
//     hub's ranking.
func Order(pref string, opts []Option) []Option {
	out := append([]Option(nil), opts...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Rank < out[j].Rank })
	if len(out) < 2 {
		return out
	}
	switch pref {
	case "fastest":
		return out
	case "cheapest":
		sort.SliceStable(out, func(i, j int) bool { return out[i].Quote < out[j].Quote })
		return out
	}
	same := true
	var maxQ credits.Micro
	var known []float64
	for _, o := range out {
		if o.Quote != out[0].Quote {
			same = false
		}
		maxQ = max(maxQ, o.Quote)
		if o.LatencyMS > 0 {
			known = append(known, o.LatencyMS)
		}
	}
	if same {
		return out
	}
	fill := float64(DefaultLatencyMS)
	if len(known) > 0 {
		sort.Float64s(known)
		fill = known[len(known)/2]
	}
	lat := func(o Option) float64 {
		if o.LatencyMS > 0 {
			return o.LatencyMS
		}
		return fill
	}
	maxL := 0.0
	for _, o := range out {
		maxL = math.Max(maxL, lat(o))
	}
	score := func(o Option) float64 {
		return (lat(o) / maxL) * ((float64(o.Quote) + 1) / (float64(maxQ) + 1))
	}
	sort.SliceStable(out, func(i, j int) bool { return score(out[i]) < score(out[j]) })
	return out
}
