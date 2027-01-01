// SPDX-License-Identifier: Apache-2.0

package packages

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
)

var (
	topKeys = []string{"schema", "id", "version", "name", "task", "file", "sha256", "runtime", "accelerators", "input", "output", "memoryMB",
		"publicKeyId", "sig", "signature", "license", "description", "nnapiAccelerator", "files", "compute", "llm"}
	nnapiRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
)

// checkNew reports what no node would accept in a manifest that Verify accepts (docs/MODEL_PACKAGE.md, "Fields"). It is
// for uploads only: a package that is already stored stays valid. The keys inside "llm" are left to the app, which
// adds some with its releases. testdata/protocol/manifests.json holds the verdicts of the hub and of the nodes.
// TODO: call it in Commit; the packages some tests of the server and the command upload are incomplete themselves.
func checkNew(manifest []byte) error {
	var keys map[string]json.RawMessage
	var m struct {
		Name         *string
		Task         string
		File         string
		Runtime      string
		Accelerators []string
		Input        *struct {
			Kind, Preprocess, Layout, DType string
			Size                            float64
			Mean, Std                       []float64
		}
		Output *struct {
			Kind       string
			Dim        float64
			Labels     string
			TopK       any
			QuantScale *float64
		}
		MemoryMB         float64
		NNAPIAccelerator *string
		Files            []struct{ Name string }
	}
	if err := json.Unmarshal(manifest, &keys); err != nil {
		return fmt.Errorf("%w: manifest.json: %v", ErrInvalid, err)
	}
	if err := json.Unmarshal(manifest, &m); err != nil {
		return fmt.Errorf("%w: manifest.json: %v", ErrInvalid, err)
	}
	var errs []string
	need := func(ok bool, problem string) {
		if !ok {
			errs = append(errs, problem)
		}
	}
	has := func(k string) bool { _, ok := keys[k]; return ok }
	oneOf := func(field, v string, allowed ...string) {
		need(slices.Contains(allowed, v), field+": must be one of "+strings.Join(allowed, ", "))
	}
	for k := range keys {
		need(slices.Contains(topKeys, k), k+": unknown field")
	}
	need(m.Name == nil || strings.TrimSpace(*m.Name) != "", "name: must be a non-empty string")
	need(!strings.Contains(m.File, ".."), "file: must be a plain file name (no paths)")
	need(m.MemoryMB >= 1 && m.MemoryMB <= 64000, "memoryMB: must be 1..64000")
	need(has("publicKeyId") == has("sig"), "publicKeyId/sig: give both or neither")
	seen := map[string]bool{}
	for i, f := range m.Files {
		need(!seen[f.Name], fmt.Sprintf("files[%d].name: listed twice", i))
		seen[f.Name] = true
	}
	if m.Task == "chat" {
		need(strings.HasSuffix(m.File, ".gguf"), "file: a chat model must end in .gguf")
		oneOf("runtime", m.Runtime, "llama.cpp")
		need(slices.Equal(m.Accelerators, []string{"cpu"}), `accelerators: a chat model runs on ["cpu"] only for now`)
		for _, k := range []string{"input", "output", "nnapiAccelerator"} {
			need(!has(k), k+": not used by a chat model")
		}
		return invalid(errs)
	}
	oneOf("task", m.Task, "image-embedding", "image-classification", "chat")
	need(strings.HasSuffix(m.File, ".tflite"), "file: must end in .tflite")
	oneOf("runtime", m.Runtime, "litert")
	need(!has("llm"), `llm: only for task "chat"`)
	need(len(m.Accelerators) > 0, "accelerators: non-empty list of gpu, npu, cpu required")
	for i, a := range m.Accelerators {
		oneOf(fmt.Sprintf("accelerators[%d]", i), a, "gpu", "npu", "cpu")
		need(!slices.Contains(m.Accelerators[:i], a), fmt.Sprintf("accelerators[%d]: duplicate %s", i, a))
	}
	need(m.NNAPIAccelerator == nil || nnapiRe.MatchString(*m.NNAPIAccelerator), "nnapiAccelerator: must match "+nnapiRe.String())
	if in := m.Input; in == nil {
		need(false, "input: object required")
	} else {
		oneOf("input.kind", in.Kind, "image")
		need(in.Size >= 1 && in.Size <= 4096 && in.Size == math.Trunc(in.Size), "input.size: must be 1..4096")
		oneOf("input.preprocess", in.Preprocess, "clip-two-view", "center-crop", "resize")
		oneOf("input.layout", in.Layout, "NCHW", "NHWC")
		oneOf("input.dtype", in.DType, "float32", "uint8")
		if in.DType == "float32" || in.Mean != nil {
			need(len(in.Mean) == 3, "input.mean: must have 3 values (R,G,B)")
		}
		if in.DType == "float32" || in.Std != nil {
			need(len(in.Std) == 3, "input.std: must have 3 values (R,G,B)")
		}
		if in.DType == "float32" {
			need(!slices.ContainsFunc(in.Std, func(v float64) bool { return v <= 0 }), "input.std: values must be > 0")
		}
	}
	if out := m.Output; out == nil {
		need(false, "output: object required")
	} else {
		need(out.QuantScale == nil || *out.QuantScale > 0, "output.quantScale: must be > 0")
		switch m.Task {
		case "image-embedding":
			oneOf("output.kind", out.Kind, "embedding")
			need(out.Dim >= 1 && out.Dim <= 65536, "output.dim: must be 1..65536")
		case "image-classification":
			oneOf("output.kind", out.Kind, "labels")
			need(out.Labels != "" && !strings.Contains(out.Labels, ".."), "output.labels: file name required")
			if k, ok := out.TopK.(float64); ok {
				need(k >= 1 && k <= 1000, "output.topK: must be 1..1000")
			}
		}
	}
	return invalid(errs)
}

func invalid(errs []string) error {
	if len(errs) == 0 {
		return nil
	}
	slices.Sort(errs)
	return fmt.Errorf("%w: manifest.json: %s", ErrInvalid, strings.Join(errs, "; "))
}
