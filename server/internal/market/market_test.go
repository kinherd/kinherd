// SPDX-License-Identifier: Apache-2.0

package market

import (
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/devclass"
)

// The worked examples with the default config.
func TestSuggestDocExamples(t *testing.T) {
	cfg := config.Default().Market
	// TV NPU, EfficientNet-Lite4 at 22 ms: 0.022 s × 0.01 × 0.6 = 0.000132 compute; 2 W × 0.022 s = 0.044 J
	// = 1.22e-8 kWh × €0.25 × 100 = 0.0000003 energy → 0.000132 (rounded), above the 0.0001 floor.
	tv := Suggest(cfg, Input{Model: "efficientnet-lite4-int8", LatencyMS: 22, LatencySource: "registry", Class: devclass.ClassNPU})
	if tv.Price != 132 || tv.Energy != 0 || tv.Low != 100 || tv.High != 264 || tv.Median != nil {
		t.Fatalf("tv %+v", tv)
	}
	if !strings.Contains(tv.Explanation, "22 ms p50 (registry) on npu") || !strings.Contains(tv.Explanation, "suggested 0.000132, typical 0.0001–0.000264") {
		t.Fatalf("explanation %q", tv.Explanation)
	}
	// Phone GPU, CLIP at 1.45 s: 0.0145 compute + 5 W × 1.45 s → 0.0000503 energy = 0.01455.
	ph := Suggest(cfg, Input{Model: "clip-l14-336", LatencyMS: 1450, LatencySource: "live", Class: devclass.ClassGPU})
	if ph.Price != 14550 || ph.Energy != 50 || ph.Low != 7275 || ph.High != 29100 {
		t.Fatalf("phone %+v", ph)
	}
	// With other market listings at 0.01, 0.02, 0.03: median 0.02 → (0.01455 + 0.02) / 2 = 0.017275, range p25–p75.
	ph = Suggest(cfg, Input{Model: "clip-l14-336", LatencyMS: 1450, LatencySource: "live", Class: devclass.ClassGPU, Others: []credits.Micro{30000, 10000, 20000}})
	if ph.Price != 17275 || *ph.Median != 20000 || ph.Low != 15000 || ph.High != 25000 || ph.Listings != 3 {
		t.Fatalf("phone with market %+v", ph)
	}
	// A tiny model is lifted to the floor; a huge one capped; per-model limits apply.
	if s := Suggest(cfg, Input{Model: "m", LatencyMS: 1, Class: devclass.ClassNPU}); s.Price != 100 || !strings.Contains(s.Explanation, "clamped") {
		t.Fatalf("floor %+v", s)
	}
	if s := Suggest(cfg, Input{Model: "m", LatencyMS: 600000, Class: devclass.ClassCPU}); s.Price != credits.Unit {
		t.Fatalf("cap %+v", s)
	}
	cfg.ModelLimits = map[string]config.PriceLimit{"big": {Min: 0.05}}
	if s := Suggest(cfg, Input{Model: "big", LatencyMS: 22, Class: devclass.ClassNPU}); s.Price != 50000 {
		t.Fatalf("model floor %+v", s)
	}
	// Unknown latency: the default, said so.
	if s := Suggest(cfg, Input{Model: "m", Class: devclass.ClassCPU}); s.LatencySource != "default" || s.LatencyMS != devclass.DefaultLatencyMS || s.Price != 7514 {
		t.Fatalf("default %+v", s)
	}
}
