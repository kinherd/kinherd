// SPDX-License-Identifier: Apache-2.0

package market

import (
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/credits"
)

func TestClassOf(t *testing.T) {
	for in, want := range map[string]string{"tflite-nnapi-npu": ClassNPU, "nnapi": ClassNPU, "qnn-hexagon": ClassNPU, "tflite-gpu": ClassGPU,
		"onnx-cpu": ClassCPU, "xnnpack": ClassCPU, "": ClassCPU, "stub": ClassCPU,
		// The backends the Android node reports.
		"nnapi:mtk-mdla_shim": ClassNPU, "nnapi:qti-dsp": ClassNPU, "nnapi:google-edgetpu": ClassNPU, "nnapi:nnapi-reference": ClassCPU,
		"nnapi:qti-gpu": ClassGPU, "litert-gpu": ClassGPU, "gpudelegate": ClassGPU, "interpreter-xnnpack": ClassCPU, "interpreter": ClassCPU,
		"cpu": ClassCPU, "coreml-ane": ClassNPU, "plane": ClassCPU} {
		if got := ClassOf(in, "", nil); got != want {
			t.Fatalf("%q → %s, want %s", in, got, want)
		}
	}
	// Live backend first, then the registry's, then the device's accelerators (first recognised entry).
	for _, c := range []struct {
		live, reg string
		acc       []string
		want      string
	}{
		{"nnapi:mtk-mdla_shim", "interpreter-xnnpack", []string{"cpu"}, ClassNPU},
		{"", "litert-gpu", []string{"npu", "cpu"}, ClassGPU},
		{"", "", []string{"gpu", "npu", "cpu"}, ClassGPU}, // the Pixel 7 Pro
		{"", "", []string{"npu", "cpu"}, ClassNPU},        // the TCL TV
		{"", "stub", []string{"dsp?", "cpu"}, ClassNPU},
		{"interpreter-xnnpack", "nnapi:mtk-mdla_shim", []string{"npu"}, ClassCPU}, // the model really runs on the CPU
		{"", "", nil, ClassCPU},
	} {
		if got := ClassOf(c.live, c.reg, c.acc); got != c.want {
			t.Fatalf("ClassOf(%q, %q, %v) = %s, want %s", c.live, c.reg, c.acc, got, c.want)
		}
	}
}

// The worked examples of docs/MARKETPLACE.md with the default config.
func TestSuggestDocExamples(t *testing.T) {
	cfg := config.Default().Market
	// TV NPU, EfficientNet-Lite4 at 22 ms: 0.022 s × 0.01 × 0.6 = 0.000132 compute; 2 W × 0.022 s = 0.044 J
	// = 1.22e-8 kWh × €0.25 × 100 = 0.0000003 energy → 0.000132 (rounded), above the 0.0001 floor.
	tv := Suggest(cfg, Input{Model: "efficientnet-lite4-int8", LatencyMS: 22, LatencySource: "registry", Class: ClassNPU})
	if tv.Price != 132 || tv.Energy != 0 || tv.Low != 100 || tv.High != 264 || tv.Median != nil {
		t.Fatalf("tv %+v", tv)
	}
	if !strings.Contains(tv.Explanation, "22 ms p50 (registry) on npu") || !strings.Contains(tv.Explanation, "suggested 0.000132, typical 0.0001–0.000264") {
		t.Fatalf("explanation %q", tv.Explanation)
	}
	// Phone GPU, CLIP at 1.45 s: 0.0145 compute + 5 W × 1.45 s → 0.0000503 energy = 0.01455.
	ph := Suggest(cfg, Input{Model: "clip-l14-336", LatencyMS: 1450, LatencySource: "live", Class: ClassGPU})
	if ph.Price != 14550 || ph.Energy != 50 || ph.Low != 7275 || ph.High != 29100 {
		t.Fatalf("phone %+v", ph)
	}
	// With other market listings at 0.01, 0.02, 0.03: median 0.02 → (0.01455 + 0.02) / 2 = 0.017275, range p25–p75.
	ph = Suggest(cfg, Input{Model: "clip-l14-336", LatencyMS: 1450, LatencySource: "live", Class: ClassGPU, Others: []credits.Micro{30000, 10000, 20000}})
	if ph.Price != 17275 || *ph.Median != 20000 || ph.Low != 15000 || ph.High != 25000 || ph.Listings != 3 {
		t.Fatalf("phone with market %+v", ph)
	}
	// A tiny model is lifted to the floor; a huge one capped; per-model limits apply.
	if s := Suggest(cfg, Input{Model: "m", LatencyMS: 1, Class: ClassNPU}); s.Price != 100 || !strings.Contains(s.Explanation, "clamped") {
		t.Fatalf("floor %+v", s)
	}
	if s := Suggest(cfg, Input{Model: "m", LatencyMS: 600000, Class: ClassCPU}); s.Price != credits.Unit {
		t.Fatalf("cap %+v", s)
	}
	cfg.ModelLimits = map[string]config.PriceLimit{"big": {Min: 0.05}}
	if s := Suggest(cfg, Input{Model: "big", LatencyMS: 22, Class: ClassNPU}); s.Price != 50000 {
		t.Fatalf("model floor %+v", s)
	}
	// Unknown latency: the default, said so.
	if s := Suggest(cfg, Input{Model: "m", Class: ClassCPU}); s.LatencySource != "default" || s.LatencyMS != DefaultLatencyMS || s.Price != 7514 {
		t.Fatalf("default %+v", s)
	}
}

func names(o []Option) string {
	var s []string
	for _, x := range o {
		s = append(s, x.Node)
	}
	return strings.Join(s, ",")
}

func TestOrder(t *testing.T) {
	opts := []Option{
		{Node: "phone", Quote: 15000, LatencyMS: 1450, Rank: 1},
		{Node: "tv", Quote: 200, LatencyMS: 22, Rank: 2},
		{Node: "pc", Quote: 50000, LatencyMS: 300, Rank: 0},
		{Node: "own", Quote: 0, LatencyMS: 2000, Rank: 3},
	}
	if got := names(Order("fastest", opts)); got != "pc,phone,tv,own" {
		t.Fatalf("fastest %s", got)
	}
	if got := names(Order("cheapest", opts)); got != "own,tv,phone,pc" {
		t.Fatalf("cheapest %s", got)
	}
	// balanced: tv 22/2000 × 201/50001 ≈ 0.00004; own 1 × 1/50001 ≈ 0.00002; phone 0.725 × 0.3 ≈ 0.22; pc 0.15 × 1 = 0.15.
	if got := names(Order("balanced", opts)); got != "own,tv,pc,phone" {
		t.Fatalf("balanced %s", got)
	}
	// Equal prices: the hub's ranking.
	eq := []Option{{Node: "a", Quote: 5, LatencyMS: 900, Rank: 0}, {Node: "b", Quote: 5, LatencyMS: 10, Rank: 1}}
	if got := names(Order("balanced", eq)); got != "a,b" {
		t.Fatalf("equal %s", got)
	}
	// Unknown latency is the median of the known ones.
	unk := []Option{{Node: "x", Quote: 100, Rank: 0}, {Node: "y", Quote: 90, LatencyMS: 1000, Rank: 1}, {Node: "z", Quote: 100, LatencyMS: 10, Rank: 2}}
	if got := names(Order("", unk)); got != "z,y,x" {
		t.Fatalf("unknown latency %s", got)
	}
}
