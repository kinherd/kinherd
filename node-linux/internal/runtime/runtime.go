// SPDX-License-Identifier: Apache-2.0

// Package runtime runs model packages on the TensorFlow Lite (LiteRT) C API with XNNPACK on the CPU: image
// decoding and preprocessing as on the Android node, interpreter management, output post-processing (dequantise,
// softmax, top-K, L2 normalisation) and the reference-model benchmarks of the probe.
package runtime

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	goruntime "runtime"
	"sort"
	"strings"
	"time"

	"kinherd.dev/hub/node-linux/internal/pkg"
	"kinherd.dev/hub/node-linux/internal/probe"
)

// ErrNoRuntime: no TFLite C library could be loaded.
var ErrNoRuntime = errors.New("no LiteRT/TFLite C library")

// TensorType is TfLiteType.
type TensorType int32

// TfLiteType values.
const (
	Float32 TensorType = 1
	Int32   TensorType = 2
	UInt8   TensorType = 3
	Int8    TensorType = 9
)

func (t TensorType) String() string {
	switch t {
	case Float32:
		return "float32"
	case Int32:
		return "int32"
	case UInt8:
		return "uint8"
	case Int8:
		return "int8"
	}
	return fmt.Sprintf("type%d", int32(t))
}

// TensorInfo describes a tensor.
type TensorInfo struct {
	Type      TensorType
	Shape     []int
	Bytes     int
	Scale     float32
	ZeroPoint int32
}

// RuntimeInfo describes the loaded library.
type RuntimeInfo struct {
	Library string // file name only
	Version string
	XNNPACK bool
}

// ProbeAPI is the probe's compute.tflite entry.
func ProbeAPI() probe.API {
	info, err := Info()
	if err != nil {
		return probe.API{Notes: err.Error()}
	}
	a := probe.API{Present: true, Usable: true, Version: info.Version, Via: "dlopen " + info.Library,
		Devices: []probe.APIDevice{{Name: "CPU", Type: "cpu"}}}
	if info.XNNPACK {
		a.Devices[0].Name = "CPU (XNNPACK)"
	}
	return a
}

// Timings are per-phase milliseconds (0.1 ms resolution), as in the Android node's "timings".
type Timings map[string]float64

func (t Timings) add(phase string, since time.Time) time.Time {
	now := time.Now()
	t[phase] += math.Round(float64(now.Sub(since).Microseconds())/100) / 10
	return now
}

// Model is a package loaded on a backend.
type Model struct {
	Pkg     *pkg.Package
	Backend string // "xnnpack-cpu"
	Threads int
	Notes   string // skipped accelerators and why
	First   bool   // loaded on the manifest's (or recipe's) first-choice accelerator
	in      TensorInfo
	out     TensorInfo
	ip      *interp
}

// LoadOptions are recipe tweaks.
type LoadOptions struct {
	Threads      int      // numThreads tweak; 0 = default
	Accelerators []string // recipe override of the manifest's order
}

// LoadModel walks the accelerators in order and keeps the first that loads (this build has only cpu).
func LoadModel(p *pkg.Package, o LoadOptions) (*Model, error) {
	accs := o.Accelerators
	if len(accs) == 0 {
		accs = p.Manifest.Accelerators
	}
	var skipped []string
	for i, acc := range accs {
		if acc != "cpu" {
			skipped = append(skipped, acc+": no "+strings.ToUpper(acc)+" backend in the Linux node yet")
			continue
		}
		threads := o.Threads
		if threads <= 0 {
			threads = DefaultThreads()
		}
		ip, err := openInterp(p.ModelPath(), threads)
		if err != nil {
			skipped = append(skipped, "cpu: "+err.Error())
			break
		}
		m := &Model{Pkg: p, Backend: ip.backend(), Threads: threads, First: i == 0, ip: ip, Notes: strings.Join(skipped, "; ")}
		if err := m.checkTensors(); err != nil {
			ip.close()
			return nil, err
		}
		if len(skipped) > 0 {
			m.Notes = "fell back, skipped " + m.Notes
		}
		return m, nil
	}
	return nil, fmt.Errorf("no accelerator could load %s (%s)", p.Manifest.ID, strings.Join(skipped, "; "))
}

// DefaultThreads is half the logical CPUs (at least 1, at most 4): a guest leaves room for its host.
func DefaultThreads() int {
	n := goruntime.NumCPU() / 2
	return max(1, min(4, n))
}

func (m *Model) checkTensors() error {
	ins, outs := m.ip.inputs(), m.ip.outputs()
	if len(ins) < 1 || len(outs) < 1 {
		return errors.New("model has no input or output tensor")
	}
	m.in, m.out = ins[0], outs[0]
	mf := m.Pkg.Manifest
	s := mf.Input.Size
	want := []int{1, s, s, 3}
	if mf.Input.Layout == "NCHW" {
		want = []int{1, 3, s, s}
	}
	if fmt.Sprint(m.in.Shape) != fmt.Sprint(want) {
		return fmt.Errorf("input tensor is %v, the manifest says %v", m.in.Shape, want)
	}
	if (mf.Input.DType == "uint8" && m.in.Type != UInt8) || (mf.Input.DType == "float32" && m.in.Type != Float32) {
		return fmt.Errorf("input tensor is %s, the manifest says %s", m.in.Type, mf.Input.DType)
	}
	switch m.out.Type {
	case Float32, UInt8, Int8:
	default:
		return fmt.Errorf("output tensor type %s is not supported", m.out.Type)
	}
	return nil
}

// Close unloads the model.
func (m *Model) Close() {
	if m.ip != nil {
		m.ip.close()
	}
}

// Label is one classification result.
type Label struct {
	Label string  `json:"label"`
	Score float64 `json:"score"`
}

// Result is a finished run.
type Result struct {
	Embedding []float64
	Labels    []Label
	Timings   Timings
	RunnerMs  float64 // render + pack + invoke + postprocess (what the benchmark percentiles use)
}

// Run decodes body, preprocesses it, invokes the model (once per view) and post-processes the output.
func (m *Model) Run(ctx context.Context, body []byte) (*Result, error) {
	t := Timings{}
	start := time.Now()
	img, err := decode(body)
	if err != nil {
		return nil, err
	}
	mark := t.add("decode", start)
	runStart := mark
	mf := m.Pkg.Manifest
	var outs [][]float32
	for _, v := range views(mf.Input.Preprocess, img.w, img.h, mf.Input.Size) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		tile := render(img, v, mf.Input.Size)
		mark = t.add("render", mark)
		in := pack(tile, mf.Input.Size, mf.Input.Layout, mf.Input.DType, mf.Input.Mean, mf.Input.Std)
		mark = t.add("pack", mark)
		raw, err := m.ip.invoke(in)
		if err != nil {
			return nil, err
		}
		mark = t.add("invoke", mark)
		outs = append(outs, m.dequantize(raw))
	}
	r := &Result{Timings: t}
	if mf.Output.Kind == "embedding" {
		r.Embedding = combine(outs, mf.Output.Normalize)
	} else {
		scores := outs[0]
		if mf.Output.Softmax {
			scores = softmax(scores)
		}
		r.Labels = topK(scores, m.Pkg.Labels, mf.Output.TopK)
	}
	mark = t.add("postprocess", mark)
	r.RunnerMs = math.Round(float64(mark.Sub(runStart).Microseconds())/100) / 10
	t.add("total", start)
	return r, nil
}

func (m *Model) dequantize(raw []byte) []float32 {
	scale, zp := m.out.Scale, m.out.ZeroPoint
	if scale <= 0 && m.Pkg.Manifest.Output.QuantScale > 0 {
		scale, zp = float32(m.Pkg.Manifest.Output.QuantScale), int32(m.Pkg.Manifest.Output.QuantZero)
	}
	switch m.out.Type {
	case Float32:
		out := make([]float32, len(raw)/4)
		for i := range out {
			out[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[4*i:]))
		}
		return out
	case UInt8:
		out := make([]float32, len(raw))
		for i, q := range raw {
			if scale > 0 {
				out[i] = float32(int32(q)-zp) * scale
			} else {
				out[i] = float32(q) / 255
			}
		}
		return out
	default: // Int8
		out := make([]float32, len(raw))
		for i, q := range raw {
			s := scale
			if s <= 0 {
				s = 1
			}
			out[i] = float32(int32(int8(q))-zp) * s
		}
		return out
	}
}

func normalize(v []float32) []float32 {
	var s float64
	for _, f := range v {
		s += float64(f) * float64(f)
	}
	inv := 1 / (math.Sqrt(s) + 1e-9)
	out := make([]float32, len(v))
	for i, f := range v {
		out[i] = float32(float64(f) * inv)
	}
	return out
}

// combine merges per-view embeddings: normalise each, sum, normalise (CLIP two-view), or average.
func combine(views [][]float32, norm bool) []float64 {
	n := len(views[0])
	sum := make([]float32, n)
	for _, raw := range views {
		v := raw
		if norm {
			v = normalize(raw)
		}
		for k := 0; k < n && k < len(v); k++ {
			sum[k] += v[k]
		}
	}
	if norm {
		sum = normalize(sum)
	} else {
		for k := range sum {
			sum[k] /= float32(len(views))
		}
	}
	out := make([]float64, n)
	for i, f := range sum {
		out[i] = float64(f)
	}
	return out
}

func softmax(x []float32) []float32 {
	mx := float32(math.Inf(-1))
	for _, f := range x {
		mx = max(mx, f)
	}
	var sum float64
	e := make([]float64, len(x))
	for i, f := range x {
		e[i] = math.Exp(float64(f - mx))
		sum += e[i]
	}
	out := make([]float32, len(x))
	for i := range e {
		out[i] = float32(e[i] / sum)
	}
	return out
}

// topK is the k best scores with their labels, best first, ties keep index order; indices beyond the label list
// are named "#<index>".
func topK(scores []float32, labels []string, k int) []Label {
	idx := make([]int, len(scores))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool { return scores[idx[a]] > scores[idx[b]] })
	if k > len(idx) {
		k = len(idx)
	}
	out := make([]Label, 0, k)
	for _, i := range idx[:k] {
		name := fmt.Sprintf("#%d", i)
		if i < len(labels) {
			name = labels[i]
		}
		out = append(out, Label{Label: name, Score: float64(scores[i])})
	}
	return out
}

// ---- probe benchmarks ----

// Bencher returns the probe's runtime benchmark (nil when there is no runtime). Reference models are written to
// cacheDir. The runtime is measured with the interpreter threads the node serves with (runThreads, 0 = the
// default), so the numbers predict what a job will see; the Go kernels of the probe use every core.
func Bencher(cacheDir string, runThreads int) probe.RuntimeBencher {
	info, err := Info()
	if err != nil {
		return nil
	}
	if runThreads <= 0 {
		runThreads = DefaultThreads()
	}
	return func(ctx context.Context, budget time.Duration, _ int) []probe.RuntimeBench {
		threads := runThreads
		rb := probe.RuntimeBench{Runtime: "tflite " + info.Version, Threads: threads, Backend: "tflite-cpu", RefModel: RefCNNName}
		if info.XNNPACK {
			rb.Backend = "xnnpack-cpu"
		}
		slot := budget / 3
		var errs []string
		if ops, err := throughput(ctx, cacheDir, "matmul-fp32.tflite", MatmulFP32(), threads, slot); err == nil {
			rb.FP32MatmulGflops = math.Round(ops/1e9*100) / 100
		} else {
			errs = append(errs, "fp32 matmul: "+err.Error())
		}
		if ops, err := throughput(ctx, cacheDir, "matmul-int8.tflite", MatmulInt8(), threads, slot); err == nil {
			rb.Int8MatmulGops = math.Round(ops/1e9*100) / 100
		} else {
			errs = append(errs, "int8 matmul: "+err.Error())
		}
		if err := refLatency(ctx, cacheDir, threads, slot, &rb); err != nil {
			errs = append(errs, "reference model: "+err.Error())
		}
		rb.Error = strings.Join(errs, "; ")
		return []probe.RuntimeBench{rb}
	}
}

func writeModel(dir, name string, b []byte) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	p := filepath.Join(dir, name)
	if cur, err := os.ReadFile(p); err == nil && string(cur) == string(b) {
		return p, nil
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return "", err
	}
	return p, os.Rename(tmp, p)
}

// throughput invokes a matmul model repeatedly for d and returns operations per second.
func throughput(ctx context.Context, dir, name string, model []byte, threads int, d time.Duration) (float64, error) {
	p, err := writeModel(dir, name, model)
	if err != nil {
		return 0, err
	}
	ip, err := openInterp(p, threads)
	if err != nil {
		return 0, err
	}
	defer ip.close()
	in := make([]byte, ip.inputs()[0].Bytes)
	for i := range in {
		in[i] = byte(i * 7)
	}
	if _, err := ip.invoke(in); err != nil { // warm-up (XNNPACK packs weights on the first run)
		return 0, err
	}
	runs := 0
	start := time.Now()
	for time.Since(start) < d && ctx.Err() == nil {
		if _, err := ip.invoke(in); err != nil {
			return 0, err
		}
		runs++
	}
	el := time.Since(start).Seconds()
	if runs == 0 || el <= 0 {
		return 0, errors.New("no complete run")
	}
	return float64(runs) * MatmulOps / el, nil
}

func refLatency(ctx context.Context, dir string, threads int, d time.Duration, rb *probe.RuntimeBench) error {
	p, err := writeModel(dir, "ref-cnn.tflite", RefCNN())
	if err != nil {
		return err
	}
	t0 := time.Now()
	ip, err := openInterp(p, threads)
	if err != nil {
		return err
	}
	defer ip.close()
	in := make([]byte, ip.inputs()[0].Bytes)
	if _, err := ip.invoke(in); err != nil {
		return err
	}
	rb.RefModelLoadMs = math.Round(float64(time.Since(t0).Microseconds())/100) / 10
	var lat []float64
	start := time.Now()
	for (time.Since(start) < d || len(lat) < 5) && ctx.Err() == nil && len(lat) < 10000 {
		s := time.Now()
		if _, err := ip.invoke(in); err != nil {
			return err
		}
		lat = append(lat, float64(time.Since(s).Microseconds())/1000)
	}
	rb.RefModelRuns = len(lat)
	rb.RefModelP50Ms, rb.RefModelP95Ms = Percentile(lat, 50), Percentile(lat, 95)
	return nil
}

// Percentile is the nearest-rank percentile, 0.1 ms resolution (as the benchmark frame wants).
func Percentile(v []float64, p float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	rank := int(math.Ceil(p / 100 * float64(len(s))))
	rank = max(1, min(len(s), rank))
	return math.Round(s[rank-1]*10) / 10
}
