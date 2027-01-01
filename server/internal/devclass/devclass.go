// SPDX-License-Identifier: Apache-2.0

// Package devclass says what kind of hardware a model runs on (npu, gpu, cpu) and in which order a request tries
// the devices that can serve it.
package devclass

import (
	"math"
	"sort"
	"strings"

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
