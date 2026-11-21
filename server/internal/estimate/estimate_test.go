// SPDX-License-Identifier: Apache-2.0

package estimate

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/probe"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/seed"
)

func loadProbe(t *testing.T, name string) *probe.Probe {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	p, err := probe.Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// catalogue is the hub's seeded catalogue (seed/registry.json), with its compute metadata.
func catalogue(t *testing.T) []Model {
	t.Helper()
	var f store.SeedFile
	if err := json.Unmarshal(seed.Registry, &f); err != nil {
		t.Fatal(err)
	}
	var out []Model
	for _, m := range f.Models {
		if m.Compute == nil {
			t.Fatalf("seed model %s has no compute metadata", m.ID)
		}
		if err := m.Compute.Validate(); err != nil {
			t.Fatalf("seed model %s: %v", m.ID, err)
		}
		out = append(out, Model{ID: m.ID, Version: m.Version, Task: m.Task, Runtime: m.Runtime, SizeMB: m.SizeMB, MemoryMB: m.MemoryMB,
			Accelerators: m.Accelerators, Compute: m.Compute})
	}
	return out
}

// seedBench is the seed registry's results for one device, as registry (not own) benchmarks.
func seedBench(t *testing.T, device string) []Bench {
	t.Helper()
	var f store.SeedFile
	if err := json.Unmarshal(seed.Registry, &f); err != nil {
		t.Fatal(err)
	}
	var out []Bench
	for _, r := range f.Results {
		if r.Device == device {
			out = append(out, Bench{Model: r.Model, Backend: r.Backend, Status: r.Status, P50MS: r.P50MS, Notes: r.Notes})
		}
	}
	return out
}

func byModel(t *testing.T, r Result, id string) Estimate {
	t.Helper()
	for _, e := range r.Estimates {
		if e.Model == id {
			return e
		}
	}
	t.Fatalf("no estimate for %s", id)
	return Estimate{}
}

func p50(t *testing.T, e Estimate) float64 {
	t.Helper()
	if e.P50MS == nil {
		t.Fatalf("%s: no p50 (%s, %v)", e.Model, e.Verdict, e.Reasons)
	}
	return *e.P50MS
}

func TestProbeEstimatesAreSane(t *testing.T) {
	models := catalogue(t)
	devs := map[string]Result{}
	for _, f := range []string{"sample-probe-docker-arm64.json", "rpi5-probe.json", "x86-laptop-probe.json"} {
		devs[f] = Run(Input{Probe: loadProbe(t, f), Models: models})
	}
	sample, pi, laptop := devs["sample-probe-docker-arm64.json"], devs["rpi5-probe.json"], devs["x86-laptop-probe.json"]
	for name, r := range devs {
		if r.Basis != "probe" || len(r.Estimates) != len(models) {
			t.Fatalf("%s: basis %s, %d estimates", name, r.Basis, len(r.Estimates))
		}
		for _, e := range r.Estimates {
			if e.Verdict == Unsupported || e.Source != SrcProbe || e.Confidence != Medium || e.Backend != "xnnpack-cpu" {
				t.Errorf("%s %s: %s via %s (%s, %s) %v", name, e.Model, e.Verdict, e.Backend, e.Source, e.Confidence, e.Reasons)
			}
		}
	}
	// The requested examples.
	if e := byModel(t, laptop, "efficientnet-lite4-int8"); e.Verdict != Runs || p50(t, e) > 100 {
		t.Errorf("EfficientNet-Lite4 int8 on the laptop: %s %v %v", e.Verdict, *e.P50MS, e.Reasons)
	}
	if e := byModel(t, pi, "clip-l14-336"); e.Verdict != RunsSlowly && e.Verdict != WontFit {
		t.Errorf("CLIP L/14 on a Pi 5: %s %v", e.Verdict, e.Reasons)
	}
	if e := byModel(t, pi, "efficientnet-lite4-int8"); e.Verdict != Runs {
		t.Errorf("EfficientNet-Lite4 on a Pi 5: %s %v", e.Verdict, e.Reasons)
	}
	if e := byModel(t, sample, "clip-l14-336"); e.Verdict != RunsSlowly || e.Memory.NeedMB < 1100 {
		t.Errorf("CLIP L/14 on the sample (CPU only, fp16 → fp32): %s need %d MB %v", e.Verdict, e.Memory.NeedMB, e.Reasons)
	}
	// Monotonic: more operations → slower on one device (same weight kind); a faster device is faster for every model.
	order := [][]string{
		{"efficientnet-lite0-int8", "efficientnet-lite2-int8", "efficientnet-lite4-int8"},
		{"mobilenet-v2-fp32", "clip-vit-b16", "clip-l14-336"},
	}
	for name, r := range devs {
		for _, chain := range order {
			for i := 1; i < len(chain); i++ {
				if a, b := p50(t, byModel(t, r, chain[i-1])), p50(t, byModel(t, r, chain[i])); a >= b {
					t.Errorf("%s: %s %.1f ms ≥ %s %.1f ms", name, chain[i-1], a, chain[i], b)
				}
			}
		}
		if a, b := p50(t, byModel(t, r, "mobilenet-v2-int8")), p50(t, byModel(t, r, "mobilenet-v2-fp32")); a >= b {
			t.Errorf("%s: int8 MobileNet %.1f ms is not faster than fp32 %.1f ms", name, a, b)
		}
	}
	for _, m := range models {
		s, l, p := p50(t, byModel(t, sample, m.ID)), p50(t, byModel(t, laptop, m.ID)), p50(t, byModel(t, pi, m.ID))
		if !(s < l && l < p) {
			t.Errorf("%s: expected sample (%.1f) < laptop (%.1f) < Pi 5 (%.1f)", m.ID, s, l, p)
		}
	}
	if !strings.Contains(strings.Join(sample.Notes, " "), "container") {
		t.Errorf("sample probe is a container: %v", sample.Notes)
	}
}

func TestBenchmarksWinAndCalibrate(t *testing.T) {
	models := catalogue(t)
	p := loadProbe(t, "rpi5-probe.json")
	base := Run(Input{Probe: p, Models: models})
	pred := p50(t, byModel(t, base, "efficientnet-lite4-int8"))
	measured := pred * 2
	in := Input{Probe: p, Models: models, Benchmarks: []Bench{{Model: "efficientnet-lite4-int8", Backend: "xnnpack-cpu", Status: "works", P50MS: &measured, Own: true}}}
	r := Run(in)
	e := byModel(t, r, "efficientnet-lite4-int8")
	if e.Source != SrcBenchmark || e.Confidence != High || p50(t, e) != measured {
		t.Fatalf("own benchmark must win: %+v", e)
	}
	other := byModel(t, r, "efficientnet-lite0-int8")
	was := p50(t, byModel(t, base, "efficientnet-lite0-int8"))
	if other.Source != SrcCalibrated || p50(t, other) < was*1.9 || p50(t, other) > was*2.1 {
		t.Fatalf("calibration ×2 expected: was %.1f, now %+v", was, other)
	}
	// A failing benchmark on the only backend: unsupported, high confidence.
	in.Benchmarks = []Bench{{Model: "clip-vit-b16", Backend: "xnnpack-cpu", Status: "fails", Notes: "unsupported op", Own: true}}
	if e := byModel(t, Run(in), "clip-vit-b16"); e.Verdict != Unsupported || e.Confidence != High {
		t.Fatalf("failing benchmark: %+v", e)
	}
}

func TestMemoryDiskRuntime(t *testing.T) {
	models := catalogue(t)
	p := loadProbe(t, "x86-laptop-probe.json")
	p.Memory.CgroupLimitMB = 1024 // systemd MemoryMax=1G
	if e := byModel(t, Run(Input{Probe: p, Models: models}), "clip-l14-336"); e.Verdict != WontFit || e.Memory.AvailableMB != 1024 {
		t.Fatalf("cgroup limit: %+v", e)
	}
	p = loadProbe(t, "x86-laptop-probe.json")
	p.Storage.DataDirFreeMB = 100
	r := Run(Input{Probe: p, Models: models})
	if e := byModel(t, r, "clip-l14-336"); e.Verdict != WontFit || !strings.Contains(strings.Join(e.Reasons, " "), "disk") {
		t.Fatalf("disk: %+v", e)
	}
	if e := byModel(t, r, "efficientnet-lite4-int8"); e.Verdict != Runs {
		t.Fatalf("a small model still fits: %+v", e)
	}
	ms := append([]Model(nil), models...)
	for i := range ms {
		ms[i].Installed = ms[i].ID == "clip-l14-336"
	}
	if e := byModel(t, Run(Input{Probe: p, Models: ms}), "clip-l14-336"); e.Verdict == WontFit {
		t.Fatalf("installed models need no disk: %+v", e)
	}
	p = loadProbe(t, "x86-laptop-probe.json")
	p.Compute.TFLite.Usable = false
	p.Bench.Runtimes = nil
	if e := byModel(t, Run(Input{Probe: p, Models: models}), "mobilenet-v2-int8"); e.Verdict != Unsupported {
		t.Fatalf("no runtime: %+v", e)
	}
}

// Android nodes send no probe yet: hello facts + the registry's benchmarks, low confidence.
func TestHelloOnly(t *testing.T) {
	models := catalogue(t)
	tv := protocol.Device{Manufacturer: "TCL", Model: "Smart TV Pro", RAMMB: 2458, Accelerators: []string{"npu", "gpu", "cpu"}}
	r := Run(Input{Device: tv, Models: models, Benchmarks: seedBench(t, "TCL Smart TV Pro")})
	if r.Basis != "hello" || r.Confidence != Low {
		t.Fatalf("basis %s confidence %s", r.Basis, r.Confidence)
	}
	if e := byModel(t, r, "efficientnet-lite4-int8"); e.Verdict != Runs || e.Source != SrcRegistry || p50(t, e) != 22 || e.Backend != "nnapi:mtk-mdla_shim" {
		t.Fatalf("lite4 on the TV: %+v", e)
	}
	if e := byModel(t, r, "clip-vit-b16"); e.Verdict != WontFit {
		t.Fatalf("CLIP B/16 ran out of memory on the TV: %+v", e)
	}
	if e := byModel(t, r, "clip-l14-336"); e.Confidence != Low || e.P50MS != nil {
		t.Fatalf("CLIP L/14 on the TV: nothing measured, nothing to scale from: %+v", e)
	}
	// Scaled from another model's benchmark on the NPU (no benchmark of lite0 + no probe).
	ms := []Model{}
	for _, m := range models {
		if m.ID != "efficientnet-lite0-int8" {
			ms = append(ms, m)
		}
	}
	ms = append(ms, Model{ID: "lite0-copy", Compute: models[2].Compute, MemoryMB: 30, Accelerators: []string{"npu", "cpu"}})
	if e := byModel(t, Run(Input{Device: tv, Models: ms, Benchmarks: seedBench(t, "TCL Smart TV Pro")}), "lite0-copy"); e.Source != SrcScaled || e.Confidence != Low {
		t.Fatalf("scaled estimate: %+v", e)
	}
	pixel := protocol.Device{Manufacturer: "Google", Model: "Pixel 7 Pro", RAMMB: 12288, Accelerators: []string{"gpu", "npu", "cpu"}}
	r = Run(Input{Device: pixel, Models: models, Benchmarks: seedBench(t, "Google Pixel 7 Pro")})
	if e := byModel(t, r, "clip-l14-336"); e.Verdict != RunsSlowly || p50(t, e) != 1450 || e.Backend != "litert-gpu" {
		t.Fatalf("CLIP L/14 on the Pixel: %+v", e)
	}
}
