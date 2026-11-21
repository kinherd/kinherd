// SPDX-License-Identifier: Apache-2.0

// Package compute is a model's compute metadata (docs/MODEL_PACKAGE.md, "compute"): what one request costs in
// operations, memory and accelerator support, so the hub can estimate how a device would run a model it has never
// run (internal/estimate). The same object appears in a package manifest (signed with it) and in the hub's
// registry catalogue (seed/registry.json "models[].compute").
package compute

import (
	"fmt"
	"regexp"
	"strings"
)

// Meta is the "compute" object. Every field is optional; absent means unknown.
type Meta struct {
	// GflopsPerInvoke is 10⁹ operations of one interpreter invoke (one multiply-add = 2, as in DEVICE_PROBE.md).
	GflopsPerInvoke float64 `json:"gflopsPerInvoke,omitempty"`
	// InvokesPerRequest is how many invokes one API request makes (clip-two-view: 2). Default 1.
	InvokesPerRequest int `json:"invokesPerRequest,omitempty"`
	// WeightDtype is the stored dtype of the weights: float32 | float16 | int8 | uint8.
	WeightDtype string `json:"weightDtype,omitempty"`
	// Quant is none | fp16-weights | dynamic-int8 | int8 (full integer).
	Quant string `json:"quant,omitempty"`
	// WeightsMB is the size of the constant tensors (MiB) as stored.
	WeightsMB float64 `json:"weightsMB,omitempty"`
	// PeakActivationMB is the peak of live intermediate tensors (MiB), on top of the weights.
	PeakActivationMB float64 `json:"peakActivationMB,omitempty"`
	// Ops are the op types that carry the operations, largest share first (TFLite builtin names).
	Ops []string `json:"ops,omitempty"`
	// Delegates: whether the whole graph is known to run on that delegate (true), known not to (false); a
	// missing key is unknown. Keys: xnnpack, gpu, nnapi, npu.
	Delegates map[string]bool `json:"delegates,omitempty"`
	// Reference is an optional measured latency on a known device (per request).
	Reference *Reference `json:"reference,omitempty"`
	// Source says how the numbers were obtained (free text, e.g. "tools/tflite_compute.py on <file>").
	Source string `json:"source,omitempty"`
}

// Reference is one measured latency.
type Reference struct {
	Device  string  `json:"device"`  // registry device name, e.g. "Google Pixel 7 Pro"
	Backend string  `json:"backend"` // e.g. "litert-gpu"
	P50MS   float64 `json:"p50ms"`   // per request
}

var (
	dtypes    = map[string]bool{"float32": true, "float16": true, "int8": true, "uint8": true, "int16": true}
	quants    = map[string]bool{"none": true, "fp16-weights": true, "dynamic-int8": true, "int8": true}
	delegates = map[string]bool{"xnnpack": true, "gpu": true, "nnapi": true, "npu": true}
	opRe      = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,47}$`)
)

// Validate checks ranges and vocabularies; all problems at once, prefixed with "compute.".
func (m *Meta) Validate() error {
	if m == nil {
		return nil
	}
	var errs []string
	bad := func(f string, a ...any) { errs = append(errs, "compute."+fmt.Sprintf(f, a...)) }
	if m.GflopsPerInvoke < 0 || m.GflopsPerInvoke > 1e6 {
		bad("gflopsPerInvoke: 0..1e6")
	}
	if m.InvokesPerRequest < 0 || m.InvokesPerRequest > 64 {
		bad("invokesPerRequest: 1..64")
	}
	if m.WeightDtype != "" && !dtypes[m.WeightDtype] {
		bad("weightDtype: float32, float16, int8, uint8 or int16")
	}
	if m.Quant != "" && !quants[m.Quant] {
		bad("quant: none, fp16-weights, dynamic-int8 or int8")
	}
	if m.WeightsMB < 0 || m.WeightsMB > 1e6 || m.PeakActivationMB < 0 || m.PeakActivationMB > 1e6 {
		bad("weightsMB/peakActivationMB: 0..1e6")
	}
	if len(m.Ops) > 32 {
		bad("ops: at most 32")
	}
	for i, o := range m.Ops {
		if !opRe.MatchString(o) {
			bad("ops[%d]: an op name like FULLY_CONNECTED", i)
		}
	}
	for k := range m.Delegates {
		if !delegates[k] {
			bad("delegates.%s: unknown (xnnpack, gpu, nnapi, npu)", k)
		}
	}
	if r := m.Reference; r != nil && (r.Device == "" || len(r.Device) > 128 || len(r.Backend) > 128 || r.P50MS <= 0 || r.P50MS > 1e7) {
		bad("reference: device (≤ 128 chars), backend and p50ms (0..1e7) are required")
	}
	if len(m.Source) > 500 {
		bad("source: at most 500 characters")
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

// Invokes is InvokesPerRequest, at least 1.
func (m *Meta) Invokes() int {
	if m == nil || m.InvokesPerRequest < 1 {
		return 1
	}
	return m.InvokesPerRequest
}

// Integer reports whether the weights are 8-bit integers (int8 / uint8 kernels apply).
func (m *Meta) Integer() bool {
	return m != nil && (m.Quant == "int8" || m.Quant == "dynamic-int8" || m.WeightDtype == "int8" || m.WeightDtype == "uint8")
}

// MatmulBound reports whether most operations are in FULLY_CONNECTED / BATCH_MATMUL (transformers), whose speed
// follows the probe's matmul throughput rather than the reference CNN's.
func (m *Meta) MatmulBound() bool {
	if m == nil || len(m.Ops) == 0 {
		return false
	}
	return m.Ops[0] == "FULLY_CONNECTED" || m.Ops[0] == "BATCH_MATMUL"
}

// Ref is Reference (nil-safe).
func (m *Meta) Ref() *Reference {
	if m == nil {
		return nil
	}
	return m.Reference
}

// Delegate reports what is known about delegate d: (value, known).
func (m *Meta) Delegate(d string) (bool, bool) {
	if m == nil || m.Delegates == nil {
		return false, false
	}
	v, ok := m.Delegates[d]
	return v, ok
}
