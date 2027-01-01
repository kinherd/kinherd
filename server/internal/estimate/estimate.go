// SPDX-License-Identifier: Apache-2.0

// Package estimate answers "what can this device run": for a device (its probe, its hello facts, the benchmarks it
// and devices like it reported) and every model of the catalogue, a verdict, the reasons, the predicted p50 latency
// per usable backend, where each number came from and how far to trust it (docs/DEVICE_PROBE.md, "Estimates").
//
// Real data always wins: a backend's latency is, in order, this node's own benchmark of the model, the registry's
// benchmark on the same device model, a prediction from the probe's micro-benchmarks calibrated by this node's
// benchmarks of other models, the uncalibrated probe prediction, and last a scaling of another model's benchmark by
// the two models' operation counts.
package estimate

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"kinherd.dev/hub/server/internal/compute"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/devclass"
	"kinherd.dev/hub/server/internal/probe"
	"kinherd.dev/hub/server/internal/protocol"
)

// Verdicts.
const (
	Runs        = "runs"
	RunsSlowly  = "runs-slowly"
	WontFit     = "wont-fit"
	Unsupported = "unsupported"
)

// Latency sources, best first.
const (
	SrcBenchmark  = "benchmark"        // this node's own benchmark frame
	SrcRegistry   = "registry"         // the registry, same device manufacturer and model
	SrcReference  = "reference"        // the model's compute.reference, same device
	SrcCalibrated = "probe+calibrated" // probe prediction × this node's measured/predicted ratio
	SrcProbe      = "probe"            // probe micro-benchmarks scaled by the model's operations
	SrcScaled     = "scaled-benchmark" // another model's benchmark on this backend, scaled by operations
	SrcNone       = "none"
)

// Confidence levels.
const (
	High   = "high"
	Medium = "medium"
	Low    = "low"
)

// Tuning. SlowMS: a request slower than this is "runs-slowly".
const (
	SlowMS = 1000.0
	// HelloFreeFraction is the share of hello ramMB assumed free when there is no probe (Android keeps much of
	// its RAM for the system; the TCL TV has ~700 MB free of 2.4 GB).
	HelloFreeFraction = 0.4
	// matmulEfficiency: a transformer's large FC/BATCH_MATMUL layers reach about this share of the probe's
	// single-FC throughput (attention, softmax and norms do the rest).
	matmulEfficiency = 0.6
	maxInt8Speedup   = 3.0
)

// Model is one catalogue entry.
type Model struct {
	ID           string
	Version      string
	Task         string
	Runtime      string // "litert" (default)
	SizeMB       float64
	MemoryMB     int
	Accelerators []string // preference order (gpu, npu, cpu); empty = any
	Compute      *compute.Meta
	Installed    bool // already on the node: no download, no disk check
}

// Bench is one benchmark result for the device.
type Bench struct {
	Model   string
	Backend string
	Status  string // works | tweaks | fails
	P50MS   *float64
	Notes   string
	Own     bool // from this node (else: the registry, same device model)
}

// Input is everything known about a device.
type Input struct {
	Probe      *probe.Probe    // nil: hello facts only
	Device     protocol.Device // hello facts; may be empty
	Benchmarks []Bench
	Models     []Model
	// Price, when set, prices a model that runs.
	Price func(model, class string, p50 float64, source string) *Suggestion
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

// Backend is one way the device could run a model.
type Backend struct {
	Backend string   `json:"backend"`
	Class   string   `json:"class"` // cpu | gpu | npu
	P50MS   *float64 `json:"p50ms"`
	Source  string   `json:"source"`
	Status  string   `json:"status,omitempty"` // from a benchmark: works | tweaks | fails
	Notes   string   `json:"notes,omitempty"`
}

// Memory is the RAM check.
type Memory struct {
	NeedMB      int    `json:"needMB"`
	AvailableMB int    `json:"availableMB,omitempty"`
	Basis       string `json:"basis"` // probe | hello | unknown
}

// Estimate is one model on the device.
type Estimate struct {
	Model      string      `json:"model"`
	Version    string      `json:"version,omitempty"`
	Task       string      `json:"task,omitempty"`
	Verdict    string      `json:"verdict"`
	Confidence string      `json:"confidence"`
	Reasons    []string    `json:"reasons"`
	Backend    string      `json:"backend,omitempty"` // the best usable backend
	P50MS      *float64    `json:"p50ms"`             // per request on that backend
	Source     string      `json:"source"`            // where that p50 came from
	Memory     Memory      `json:"memory"`
	Backends   []Backend   `json:"backends"`
	Installed  bool        `json:"installed,omitempty"`
	Price      *Suggestion `json:"price,omitempty"`
}

// Result is the whole answer.
type Result struct {
	Basis      string     `json:"basis"` // probe | hello | probe+hello
	Confidence string     `json:"confidence"`
	Device     DeviceInfo `json:"device"`
	Notes      []string   `json:"notes,omitempty"`
	Estimates  []Estimate `json:"estimates"`
}

// DeviceInfo summarises what the estimate is based on.
type DeviceInfo struct {
	Name          string        `json:"name"`
	Arch          string        `json:"arch,omitempty"`
	RAMMB         int           `json:"ramMB,omitempty"`
	AvailableMB   int           `json:"availableMB,omitempty"`
	DiskFreeMB    int           `json:"diskFreeMB,omitempty"`
	Accelerators  []string      `json:"accelerators"`
	Runtimes      []RuntimeInfo `json:"runtimes,omitempty"`
	Container     string        `json:"container,omitempty"`
	Virtualized   string        `json:"virtualization,omitempty"`
	MemCopyGBpsMT float64       `json:"memCopyGBpsMT,omitempty"`
}

// RuntimeInfo is one benchmarked backend of the probe, with the throughput the estimator derives from it.
type RuntimeInfo struct {
	Backend          string  `json:"backend"`
	Class            string  `json:"class"`
	RefModelP50Ms    float64 `json:"refModelP50Ms,omitempty"`
	RefGflops        float64 `json:"refGflops,omitempty"` // aigw-ref-cnn-v1 GFLOP / p50
	FP32MatmulGflops float64 `json:"fp32MatmulGflops,omitempty"`
	Int8MatmulGops   float64 `json:"int8MatmulGops,omitempty"`
}

func ptr(v float64) *float64 {
	v = math.Round(v*10) / 10
	return &v
}

// Run estimates every model of in.Models.
func Run(in Input) Result {
	res := Result{Estimates: []Estimate{}}
	p := in.Probe
	switch {
	case p != nil && in.Device.Manufacturer != "":
		res.Basis = "probe+hello"
	case p != nil:
		res.Basis = "probe"
	default:
		res.Basis = "hello"
	}
	res.Device = deviceInfo(in)
	res.Confidence = Medium
	if p == nil {
		res.Confidence = Low
		res.Notes = append(res.Notes, "no device probe: memory is assumed from hello ramMB and latency comes only from benchmarks (low confidence)")
	} else if len(res.Device.Runtimes) == 0 {
		res.Confidence = Low
		res.Notes = append(res.Notes, "the probe has no runtime micro-benchmarks (bench skipped or failed): latency only from benchmarks")
	}
	if p != nil && p.Excluded() {
		res.Notes = append(res.Notes, "the node runs in a container or VM: figures describe its share of the host (kept out of registry aggregates)")
	}
	cal := calibration(in, res.Device.Runtimes)
	for _, m := range in.Models {
		res.Estimates = append(res.Estimates, estimateModel(in, res.Device, cal, m))
	}
	sort.SliceStable(res.Estimates, func(i, j int) bool {
		a, b := verdictRank(res.Estimates[i].Verdict), verdictRank(res.Estimates[j].Verdict)
		if a != b {
			return a < b
		}
		return res.Estimates[i].Model < res.Estimates[j].Model
	})
	return res
}

func verdictRank(v string) int {
	return map[string]int{Runs: 0, RunsSlowly: 1, WontFit: 2, Unsupported: 3}[v]
}

func deviceInfo(in Input) DeviceInfo {
	d := DeviceInfo{Accelerators: []string{}}
	p := in.Probe
	if in.Device.Manufacturer != "" || in.Device.Model != "" {
		d.Name = strings.TrimSpace(in.Device.Manufacturer + " " + in.Device.Model)
	}
	d.RAMMB = in.Device.RAMMB
	for _, a := range in.Device.Accelerators {
		if c := devclass.BackendClass(a); c != "" && !contains(d.Accelerators, c) {
			d.Accelerators = append(d.Accelerators, c)
		}
	}
	if p == nil {
		if d.Name == "" {
			d.Name = "unknown device"
		}
		if d.RAMMB > 0 {
			d.AvailableMB = int(float64(d.RAMMB) * HelloFreeFraction)
		}
		return d
	}
	if d.Name == "" {
		d.Name = p.Class().Name()
	}
	d.Arch = p.OS.Arch
	if d.RAMMB == 0 {
		d.RAMMB = p.Memory.TotalMB
	}
	d.AvailableMB = p.UsableMB()
	d.DiskFreeMB = p.Storage.DataDirFreeMB
	d.Container, d.Virtualized = p.OS.Container, p.OS.Virtualization
	if p.Bench != nil {
		d.MemCopyGBpsMT = p.Bench.MemCopyGBpsMT
		for _, r := range p.Bench.Runtimes {
			if r.Error != "" || (r.RefModelP50Ms <= 0 && r.FP32MatmulGflops <= 0) {
				continue
			}
			ri := RuntimeInfo{Backend: r.Backend, Class: classOf(r.Backend), RefModelP50Ms: r.RefModelP50Ms, FP32MatmulGflops: r.FP32MatmulGflops,
				Int8MatmulGops: r.Int8MatmulGops}
			if r.RefModelP50Ms > 0 && (r.RefModel == "" || r.RefModel == probe.RefModel) {
				ri.RefGflops = math.Round(probe.RefModelGflops/(r.RefModelP50Ms/1000)*10) / 10
			}
			d.Runtimes = append(d.Runtimes, ri)
			if !contains(d.Accelerators, ri.Class) {
				d.Accelerators = append(d.Accelerators, ri.Class)
			}
		}
	}
	if len(d.Accelerators) == 0 && (p.Compute.TFLite.Usable || p.OS.Family == "android") {
		d.Accelerators = append(d.Accelerators, devclass.ClassCPU)
	}
	return d
}

func classOf(backend string) string {
	if c := devclass.BackendClass(backend); c != "" {
		return c
	}
	return devclass.ClassCPU
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// requestGflops is the operations of one request, 0 when unknown.
func requestGflops(m *compute.Meta) float64 {
	if m == nil {
		return 0
	}
	return m.GflopsPerInvoke * float64(m.Invokes())
}

// predict is the probe-based p50 (ms per request) of a model on one benchmarked runtime; 0 when it cannot say.
func predict(rt RuntimeInfo, memGBps float64, m *compute.Meta) float64 {
	if m == nil || m.GflopsPerInvoke <= 0 {
		return 0
	}
	thr := rt.RefGflops // GFLOP/s on a MobileNet-style fp32 CNN
	if m.MatmulBound() && rt.FP32MatmulGflops > 0 {
		thr = rt.FP32MatmulGflops * matmulEfficiency
	}
	if thr <= 0 {
		return 0
	}
	if m.Integer() && rt.Int8MatmulGops > 0 && rt.FP32MatmulGflops > 0 {
		thr *= math.Max(1, math.Min(maxInt8Speedup, rt.Int8MatmulGops/rt.FP32MatmulGflops))
	}
	invoke := m.GflopsPerInvoke / thr * 1000
	// Memory-bandwidth floor: every weight is read once per invoke.
	if memGBps > 0 && m.WeightsMB > 0 {
		w := m.WeightsMB
		if m.WeightDtype == "float16" && rt.Class == devclass.ClassCPU {
			w *= 2 // expanded to fp32 at load
		}
		invoke = math.Max(invoke, w*(1<<20)/(memGBps*1e9)*1000)
	}
	return invoke * float64(m.Invokes())
}

// calibration is, per backend class, the median of measured / predicted over this node's own benchmarks of models
// with compute metadata (clamped to 0.25–4); missing when there is nothing to compare.
func calibration(in Input, rts []RuntimeInfo) map[string]float64 {
	byID := map[string]*compute.Meta{}
	for _, m := range in.Models {
		byID[m.ID] = m.Compute
	}
	ratios := map[string][]float64{}
	for _, b := range in.Benchmarks {
		if !b.Own || b.Status == "fails" || b.P50MS == nil || *b.P50MS <= 0 {
			continue
		}
		cls := classOf(b.Backend)
		rt, ok := runtimeFor(rts, b.Backend, cls)
		if !ok {
			continue
		}
		if pred := predict(rt, memBW(in), byID[b.Model]); pred > 0 {
			ratios[cls] = append(ratios[cls], *b.P50MS/pred)
		}
	}
	out := map[string]float64{}
	for c, r := range ratios {
		sort.Float64s(r)
		out[c] = math.Max(0.25, math.Min(4, r[len(r)/2]))
	}
	return out
}

func memBW(in Input) float64 {
	if in.Probe != nil && in.Probe.Bench != nil {
		return in.Probe.Bench.MemCopyGBpsMT
	}
	return 0
}

// runtimeFor finds the probe runtime of a backend: the same name, else the same class.
func runtimeFor(rts []RuntimeInfo, backend, class string) (RuntimeInfo, bool) {
	for _, r := range rts {
		if strings.EqualFold(r.Backend, backend) {
			return r, true
		}
	}
	for _, r := range rts {
		if r.Class == class {
			return r, true
		}
	}
	return RuntimeInfo{}, false
}

// delegateBlocked reports why a model cannot use a backend class, from its compute.delegates ("" = no objection).
func delegateBlocked(m *compute.Meta, class string) string {
	switch class {
	case devclass.ClassGPU:
		if v, ok := m.Delegate("gpu"); ok && !v {
			return "the graph does not run on the GPU delegate"
		}
	case devclass.ClassNPU:
		v1, k1 := m.Delegate("nnapi")
		v2, k2 := m.Delegate("npu")
		if (k1 || k2) && !v1 && !v2 {
			return "the graph does not run on the NPU (NNAPI) delegate"
		}
	}
	return ""
}

func estimateModel(in Input, dev DeviceInfo, cal map[string]float64, m Model) Estimate {
	e := Estimate{Model: m.ID, Version: m.Version, Task: m.Task, Reasons: []string{}, Backends: []Backend{}, Installed: m.Installed, Source: SrcNone}
	p := in.Probe
	c := m.Compute
	var blockers []string // unsupported
	var fit []string      // wont-fit

	// Runtime.
	if rt := m.Runtime; rt != "" && rt != "litert" {
		blockers = append(blockers, fmt.Sprintf("needs runtime %q; nodes run LiteRT/TFLite", rt))
	} else if p != nil && !p.Compute.TFLite.Usable && p.OS.Family != "android" {
		blockers = append(blockers, "no usable TFLite/LiteRT runtime on the device (compute.tflite.usable is false)")
	}

	// Candidate backends: the probe's benchmarked runtimes, the benchmarks' backends, the hello accelerators.
	type cand struct {
		b      Backend
		rt     *RuntimeInfo
		denied string
	}
	var cands []*cand
	seen := map[string]*cand{}
	add := func(name, class string) *cand {
		k := strings.ToLower(name)
		if x, ok := seen[k]; ok {
			return x
		}
		x := &cand{b: Backend{Backend: name, Class: class, Source: SrcNone}}
		seen[k] = x
		cands = append(cands, x)
		return x
	}
	for i := range dev.Runtimes {
		r := dev.Runtimes[i]
		add(r.Backend, r.Class).rt = &r
	}
	for _, b := range in.Benchmarks {
		if b.Model == m.ID && b.Backend != "" {
			add(b.Backend, classOf(b.Backend))
		}
	}
	for _, a := range dev.Accelerators {
		has := false
		for _, x := range cands {
			has = has || x.b.Class == a
		}
		if !has {
			add(a, a)
		}
	}
	allowed := func(class string) bool {
		if len(m.Accelerators) == 0 {
			return true
		}
		for _, a := range m.Accelerators {
			if devclass.BackendClass(a) == class {
				return true
			}
		}
		return false
	}
	for _, x := range cands {
		switch {
		case !allowed(x.b.Class):
			x.denied = "the package does not list " + x.b.Class
		case delegateBlocked(c, x.b.Class) != "":
			x.denied = delegateBlocked(c, x.b.Class)
		}
	}

	// Latency per backend, best source first. A failure without a backend is a load failure of the model.
	oom := false
	for _, b := range in.Benchmarks {
		if b.Model == m.ID && b.Backend == "" && b.Status == "fails" && looksOOM(b.Notes) {
			oom = true
		}
	}
	for _, x := range cands {
		if x.denied != "" {
			continue
		}
		if b, ok := benchFor(in.Benchmarks, m.ID, x.b.Backend, true); ok {
			setFromBench(&x.b, b, SrcBenchmark)
		} else if b, ok := benchFor(in.Benchmarks, m.ID, x.b.Backend, false); ok {
			setFromBench(&x.b, b, SrcRegistry)
		} else if r := c.Ref(); r != nil && in.Device.Manufacturer != "" && strings.EqualFold(r.Device, dev.Name) && classOf(r.Backend) == x.b.Class {
			x.b.P50MS, x.b.Source = ptr(r.P50MS), SrcReference
		} else if x.rt != nil {
			if pred := predict(*x.rt, dev.MemCopyGBpsMT, c); pred > 0 {
				if k, ok := cal[x.b.Class]; ok {
					x.b.P50MS, x.b.Source = ptr(pred*k), SrcCalibrated
					x.b.Notes = fmt.Sprintf("probe prediction × %.2f (this node's benchmarks vs predictions)", k)
				} else {
					x.b.P50MS, x.b.Source = ptr(pred), SrcProbe
				}
			}
		}
		if x.b.P50MS == nil && x.b.Status == "" {
			if v, note := scaled(in, m, x.b.Class); v > 0 {
				x.b.P50MS, x.b.Source, x.b.Notes = ptr(v), SrcScaled, note
			}
		}
		if x.b.Status == "fails" && looksOOM(x.b.Notes) {
			oom = true
		}
	}

	// Memory.
	need := float64(m.MemoryMB)
	cpuOnly := true
	for _, x := range cands {
		if x.denied == "" && x.b.Status != "fails" && x.b.Class != devclass.ClassCPU {
			cpuOnly = false
		}
	}
	if c != nil {
		w := c.WeightsMB
		if w == 0 {
			w = m.SizeMB
		}
		if c.WeightDtype == "float16" && cpuOnly {
			w *= 2
			if w > need {
				e.Reasons = append(e.Reasons, fmt.Sprintf("fp16 weights expand to fp32 on the CPU: ~%.0f MB", w))
			}
		}
		need = math.Max(need, w) + c.PeakActivationMB
	}
	e.Memory = Memory{NeedMB: int(math.Ceil(need)), Basis: "unknown"}
	if p != nil {
		e.Memory.AvailableMB, e.Memory.Basis = dev.AvailableMB, "probe"
	} else if dev.AvailableMB > 0 {
		e.Memory.AvailableMB, e.Memory.Basis = dev.AvailableMB, "hello"
	}
	if e.Memory.AvailableMB > 0 && need > float64(e.Memory.AvailableMB) {
		msg := fmt.Sprintf("needs ~%d MB of RAM; %d MB available", e.Memory.NeedMB, e.Memory.AvailableMB)
		if e.Memory.Basis == "hello" {
			msg += fmt.Sprintf(" (assumed %.0f %% of %d MB, no probe)", HelloFreeFraction*100, dev.RAMMB)
		}
		fit = append(fit, msg)
	}
	if oom {
		fit = append(fit, "a benchmark ran out of memory")
	}
	if p != nil && !m.Installed && m.SizeMB > 0 && p.Storage.DataDirFreeMB > 0 && m.SizeMB*1.1 > float64(p.Storage.DataDirFreeMB) {
		fit = append(fit, fmt.Sprintf("needs ~%.0f MB of disk; %d MB free", m.SizeMB*1.1, p.Storage.DataDirFreeMB))
	}

	// Usable backends and the best one.
	var best *Backend
	usable := 0
	for _, x := range cands {
		if x.denied != "" {
			continue
		}
		e.Backends = append(e.Backends, x.b)
		if x.b.Status == "fails" {
			continue
		}
		usable++
		if x.b.P50MS != nil && (best == nil || best.P50MS == nil || *x.b.P50MS < *best.P50MS) {
			bb := x.b
			best = &bb
		} else if best == nil {
			bb := x.b
			best = &bb
		}
	}
	if len(cands) == 0 {
		blockers = append(blockers, "the device reports no accelerator or runtime")
	} else if len(e.Backends) == 0 {
		var why []string
		for _, x := range cands {
			why = append(why, x.b.Backend+": "+x.denied)
		}
		blockers = append(blockers, "no usable backend ("+strings.Join(why, "; ")+")")
	} else if usable == 0 && !oom {
		blockers = append(blockers, "every backend failed in a benchmark")
	}

	// Verdict.
	if best != nil {
		e.Backend, e.P50MS, e.Source = best.Backend, best.P50MS, best.Source
	}
	switch {
	case len(blockers) > 0:
		e.Verdict, e.Reasons = Unsupported, append(blockers, e.Reasons...)
		e.Confidence = factConfidence(p, in.Benchmarks, m.ID)
		return e
	case len(fit) > 0:
		e.Verdict, e.Reasons = WontFit, append(fit, e.Reasons...)
		e.Confidence = factConfidence(p, in.Benchmarks, m.ID)
		if e.Memory.Basis == "hello" && !oom {
			e.Confidence = Low
		}
		return e
	}
	e.Confidence = latencyConfidence(e.Source)
	if e.P50MS == nil {
		e.Verdict = Runs
		e.Confidence = Low
		why := "no latency data"
		if c == nil || c.GflopsPerInvoke <= 0 {
			why += " (the model has no compute metadata)"
		}
		e.Reasons = append([]string{"fits in memory; " + why}, e.Reasons...)
	} else if *e.P50MS > SlowMS {
		e.Verdict = RunsSlowly
		e.Reasons = append([]string{fmt.Sprintf("≈%s per request on %s (%s), over %s", fmtMS(*e.P50MS), e.Backend, e.Source, fmtMS(SlowMS))}, e.Reasons...)
	} else {
		e.Verdict = Runs
		e.Reasons = append([]string{fmt.Sprintf("≈%s per request on %s (%s)", fmtMS(*e.P50MS), e.Backend, e.Source)}, e.Reasons...)
	}
	if in.Price != nil && e.P50MS != nil {
		src := "estimate"
		if e.Source == SrcBenchmark || e.Source == SrcRegistry {
			src = "registry"
		}
		e.Price = in.Price(m.ID, classOf(e.Backend), *e.P50MS, src)
	}
	return e
}

func latencyConfidence(src string) string {
	switch src {
	case SrcBenchmark:
		return High
	case SrcRegistry, SrcReference, SrcCalibrated, SrcProbe:
		return Medium
	}
	return Low
}

// factConfidence: a wont-fit / unsupported verdict from the probe or this node's benchmark is reliable.
func factConfidence(p *probe.Probe, bs []Bench, model string) string {
	for _, b := range bs {
		if b.Own && b.Model == model {
			return High
		}
	}
	if p != nil {
		return Medium
	}
	return Low
}

func looksOOM(s string) bool {
	s = strings.ToLower(s)
	return strings.Contains(s, "out of memory") || strings.Contains(s, "oom") || strings.Contains(s, "cannot allocate")
}

// benchFor is the benchmark of model on backend (own = this node's), "works"/"tweaks" with a p50 preferred.
func benchFor(bs []Bench, model, backend string, own bool) (Bench, bool) {
	var found *Bench
	for i := range bs {
		b := bs[i]
		if b.Own != own || b.Model != model || !strings.EqualFold(b.Backend, backend) {
			continue
		}
		if found == nil || (found.P50MS == nil && b.P50MS != nil && b.Status != "fails") {
			found = &b
		}
	}
	if found == nil {
		return Bench{}, false
	}
	return *found, true
}

func setFromBench(b *Backend, r Bench, src string) {
	b.Source, b.Status, b.Notes = src, r.Status, trunc(r.Notes, 200)
	if r.Status != "fails" && r.P50MS != nil {
		b.P50MS = ptr(*r.P50MS)
	}
}

// scaled predicts model m on a backend class from another model's benchmark on the same class: p50 × the ratio of
// operations per request, ×/÷ 2 between integer and float weights. The benchmarked model nearest in operations wins.
func scaled(in Input, m Model, class string) (float64, string) {
	g := requestGflops(m.Compute)
	if g <= 0 {
		return 0, ""
	}
	byID := map[string]*compute.Meta{}
	for _, x := range in.Models {
		byID[x.ID] = x.Compute
	}
	bestD, bestV, note := math.Inf(1), 0.0, ""
	for _, b := range in.Benchmarks {
		if b.Model == m.ID || b.Status == "fails" || b.P50MS == nil || classOf(b.Backend) != class {
			continue
		}
		bc := byID[b.Model]
		bg := requestGflops(bc)
		if bg <= 0 {
			continue
		}
		v := *b.P50MS * g / bg
		if m.Compute.Integer() && !bc.Integer() {
			v /= 2
		} else if !m.Compute.Integer() && bc.Integer() {
			v *= 2
		}
		if d := math.Abs(math.Log(g / bg)); d < bestD {
			bestD, bestV = d, v
			note = fmt.Sprintf("scaled from %s (%s on %s) by operations", b.Model, fmtMS(*b.P50MS), b.Backend)
		}
	}
	return bestV, note
}

func fmtMS(ms float64) string {
	switch {
	case ms >= 1000:
		return fmt.Sprintf("%.1f s", ms/1000)
	case ms >= 10:
		return fmt.Sprintf("%.0f ms", ms)
	}
	return fmt.Sprintf("%.1f ms", ms)
}

func trunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
