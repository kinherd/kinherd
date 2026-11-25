// SPDX-License-Identifier: Apache-2.0

// Package pkg reads, verifies and installs model packages (docs/MODEL_PACKAGE.md, schema 1) exactly like the
// Android node's ModelManifest / ModelRegistry / PackageInstaller: a signed manifest (Ed25519 over RFC 8785
// canonical JSON), the model file checked against the signed sha256, the labels file against the signed
// output.labelsSha256 (or its files[] entry), staged and moved into place with one rename.
package pkg

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
)

// ManifestName is the manifest file of a package.
const ManifestName = "manifest.json"

var (
	idRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	// VersionRe is a package version, as the hub stores it (server/internal/packages): it is used in path names.
	VersionRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,63}$`)
	hex64Re   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	fileRe    = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
	nnapiRe   = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	topKeys   = map[string]bool{"schema": true, "id": true, "version": true, "name": true, "task": true, "file": true, "sha256": true,
		"runtime": true, "accelerators": true, "input": true, "output": true, "memoryMB": true, "publicKeyId": true, "sig": true,
		"license": true, "description": true, "nnapiAccelerator": true, "signature": true, "files": true,
		"compute": true}
)

// Manifest is a validated manifest.json.
type Manifest struct {
	ID, Version, Name, Task, File, SHA256, Runtime string
	Accelerators                                   []string
	Input                                          Input
	Output                                         Output
	MemoryMB                                       int
	NNAPIAccelerator                               string
	Files                                          []FileHash
	SignatureKeyID                                 string
	Doc                                            map[string]any // the parsed document (for signature checks)
}

// Input describes the model input.
type Input struct {
	Kind, Preprocess, Layout, DType string
	Size                            int
	Mean, Std                       []float32 // float32 only
}

// Output describes the model output.
type Output struct {
	Kind         string // embedding | labels
	Dim          int
	Normalize    bool
	Labels       string
	LabelsSHA256 string
	TopK         int
	Softmax      bool
	QuantScale   float64
	QuantZero    int
}

// FileHash is one files[] entry.
type FileHash struct{ Name, SHA256 string }

// ManifestError lists every problem at once.
type ManifestError struct{ Problems []string }

func (e *ManifestError) Error() string { return strings.Join(e.Problems, "; ") }

// ParseManifest validates doc (from trust.ParseObject) against schema 1.
func ParseManifest(doc map[string]any) (*Manifest, error) {
	var errs []string
	bad := func(f string, a ...any) { errs = append(errs, fmt.Sprintf(f, a...)) }
	for k := range doc {
		if !topKeys[k] {
			bad("%s: unknown field", k)
		}
	}
	m := &Manifest{Doc: doc}
	if n, ok := num(doc["schema"]); !ok || n != 1 {
		bad("schema: must be 1")
	}
	str := func(o map[string]any, k, prefix string, required bool) string {
		v, present := o[k]
		if !present || v == nil {
			if required {
				bad("%s%s: required", prefix, k)
			}
			return ""
		}
		s, ok := v.(string)
		if !ok || strings.TrimSpace(s) == "" {
			bad("%s%s: must be a non-empty string", prefix, k)
			return ""
		}
		return s
	}
	fileName := func(o map[string]any, k, prefix string) string {
		s, _ := o[k].(string)
		if s == "" {
			bad("%s%s: file name required", prefix, k)
			return ""
		}
		if !fileRe.MatchString(s) || strings.Contains(s, "..") || strings.HasPrefix(s, ".") {
			bad("%s%s: must be a plain file name (no paths)", prefix, k)
			return ""
		}
		return s
	}
	m.ID = str(doc, "id", "", true)
	if m.ID != "" && !idRe.MatchString(m.ID) {
		bad("id: must match %s", idRe)
	}
	m.Version = str(doc, "version", "", true)
	if m.Version != "" && !VersionRe.MatchString(m.Version) {
		bad("version: must match %s", VersionRe)
	}
	m.Name = str(doc, "name", "", false)
	if m.Name == "" {
		m.Name = m.ID
	}
	m.Task = str(doc, "task", "", true)
	if m.Task != "" && m.Task != "image-embedding" && m.Task != "image-classification" {
		bad("task: must be one of image-embedding, image-classification")
	}
	m.File = fileName(doc, "file", "")
	if m.File != "" && !strings.HasSuffix(m.File, ".tflite") {
		bad("file: must end in .tflite")
	}
	m.SHA256 = str(doc, "sha256", "", true)
	if m.SHA256 != "" && !hex64Re.MatchString(m.SHA256) {
		bad("sha256: must be 64 lowercase hex chars")
	}
	m.Runtime = str(doc, "runtime", "", true)
	if m.Runtime != "" && m.Runtime != "litert" {
		bad(`runtime: only "litert" is supported`)
	}
	if a, ok := doc["accelerators"].([]any); !ok || len(a) == 0 {
		bad("accelerators: non-empty list of gpu|npu|cpu required")
	} else {
		seen := map[string]bool{}
		for i, v := range a {
			s, _ := v.(string)
			switch {
			case s != "gpu" && s != "npu" && s != "cpu":
				bad("accelerators[%d]: must be gpu, npu or cpu", i)
			case seen[s]:
				bad("accelerators[%d]: duplicate %s", i, s)
			default:
				seen[s] = true
				m.Accelerators = append(m.Accelerators, s)
			}
		}
	}
	if in, ok := doc["input"].(map[string]any); !ok {
		bad("input: object required")
	} else {
		m.Input = Input{Kind: str(in, "kind", "input.", true), Preprocess: str(in, "preprocess", "input.", true), Layout: str(in, "layout", "input.", true),
			DType: str(in, "dtype", "input.", true)}
		if m.Input.Kind != "" && m.Input.Kind != "image" {
			bad(`input.kind: must be "image"`)
		}
		if n, ok := num(in["size"]); !ok || n < 1 || n > 4096 || n != math.Trunc(n) {
			bad("input.size: must be 1..4096")
		} else {
			m.Input.Size = int(n)
		}
		if p := m.Input.Preprocess; p != "" && p != "clip-two-view" && p != "center-crop" && p != "resize" {
			bad("input.preprocess: must be one of clip-two-view, center-crop, resize")
		}
		if l := m.Input.Layout; l != "" && l != "NCHW" && l != "NHWC" {
			bad("input.layout: must be one of NCHW, NHWC")
		}
		if d := m.Input.DType; d != "" && d != "float32" && d != "uint8" {
			bad("input.dtype: must be one of float32, uint8")
		}
		floats3 := func(k string) []float32 {
			a, present := in[k]
			if !present {
				return nil
			}
			arr, ok := a.([]any)
			if !ok || len(arr) != 3 {
				bad("input.%s: must have 3 values (R,G,B)", k)
				return nil
			}
			out := make([]float32, 3)
			for i, v := range arr {
				f, ok := num(v)
				if !ok {
					bad("input.%s[%d]: must be a number", k, i)
					return nil
				}
				out[i] = float32(f)
			}
			return out
		}
		m.Input.Mean, m.Input.Std = floats3("mean"), floats3("std")
		if m.Input.DType == "float32" {
			if m.Input.Mean == nil {
				bad("input.mean: 3 numbers required for float32")
			}
			if m.Input.Std == nil {
				bad("input.std: 3 numbers required for float32")
			} else {
				for _, s := range m.Input.Std {
					if !(s > 0) {
						bad("input.std: values must be > 0")
						break
					}
				}
			}
		}
	}
	if out, ok := doc["output"].(map[string]any); !ok {
		bad("output: object required")
	} else {
		o := &m.Output
		o.Kind, _ = out["kind"].(string)
		if qs, present := out["quantScale"]; present {
			if f, ok := num(qs); !ok || !(f > 0) {
				bad("output.quantScale: must be > 0")
			} else {
				o.QuantScale = f
			}
		}
		if qz, ok := num(out["quantZeroPoint"]); ok {
			o.QuantZero = int(qz)
		}
		switch o.Kind {
		case "embedding":
			if n, ok := num(out["dim"]); !ok || n < 1 || n > 65536 {
				bad("output.dim: must be 1..65536")
			} else {
				o.Dim = int(n)
			}
			o.Normalize = true
			if b, ok := out["normalize"].(bool); ok {
				o.Normalize = b
			}
		case "labels":
			o.Labels = fileName(out, "labels", "output.")
			o.TopK = 5
			if n, ok := num(out["topK"]); ok {
				o.TopK = int(n)
			}
			if o.TopK < 1 || o.TopK > 1000 {
				bad("output.topK: must be 1..1000")
			}
			o.Softmax, _ = out["softmax"].(bool)
			if s, present := out["labelsSha256"]; present {
				o.LabelsSHA256, _ = s.(string)
				if !hex64Re.MatchString(o.LabelsSHA256) {
					bad("output.labelsSha256: must be 64 lowercase hex chars")
				}
			}
		default:
			bad(`output.kind: must be "embedding" or "labels"`)
		}
		if m.Task == "image-embedding" && o.Kind != "embedding" && o.Kind != "" {
			bad("output.kind: task image-embedding needs embedding")
		}
		if m.Task == "image-classification" && o.Kind != "labels" && o.Kind != "" {
			bad("output.kind: task image-classification needs labels")
		}
	}
	if n, ok := num(doc["memoryMB"]); !ok || n < 1 || n > 64000 {
		bad("memoryMB: must be 1..64000")
	} else {
		m.MemoryMB = int(n)
	}
	_, hasPK := doc["publicKeyId"]
	_, hasSig := doc["sig"]
	if hasPK != hasSig {
		bad("publicKeyId/sig: give both or neither")
	}
	if s, present := doc["signature"]; present {
		so, _ := s.(map[string]any)
		kid, _ := so["keyId"].(string)
		sig, _ := so["sig"].(string)
		if kid == "" || sig == "" {
			bad(`signature: must be {"keyId", "sig"}`)
		}
		m.SignatureKeyID = kid
	}
	if f, present := doc["files"]; present {
		arr, ok := f.([]any)
		if !ok {
			bad("files: must be an array of {name, sha256}")
		}
		seen := map[string]bool{}
		for i, e := range arr {
			o, _ := e.(map[string]any)
			n, _ := o["name"].(string)
			s, _ := o["sha256"].(string)
			if n == "" || strings.ContainsAny(n, `/\`) || strings.HasPrefix(n, ".") {
				bad("files[%d].name: a plain file name", i)
				continue
			}
			if !hex64Re.MatchString(s) {
				bad("files[%d].sha256: must be 64 lowercase hex chars", i)
				continue
			}
			if seen[n] {
				bad("files[%d].name: listed twice", i)
			}
			seen[n] = true
			if n == m.File && s != m.SHA256 {
				bad("files[%d]: hash differs from sha256", i)
			}
			if n == m.Output.Labels && m.Output.LabelsSHA256 != "" && s != m.Output.LabelsSHA256 {
				bad("files[%d]: hash differs from output.labelsSha256", i)
			}
			m.Files = append(m.Files, FileHash{n, s})
		}
	}
	// compute: estimator metadata for the hub (docs/MODEL_PACKAGE.md); the node only checks its shape.
	if v, ok := doc["compute"]; ok {
		if _, isObj := v.(map[string]any); !isObj {
			bad("compute: must be an object")
		}
	}
	if v := str(doc, "nnapiAccelerator", "", false); v != "" {
		m.NNAPIAccelerator = v
		if !nnapiRe.MatchString(v) {
			bad("nnapiAccelerator: must match %s", nnapiRe)
		}
	}
	if len(errs) > 0 {
		return nil, &ManifestError{errs}
	}
	return m, nil
}

// LabelsSHA256 is the signed hash of the labels file: output.labelsSha256, else its files[] entry; "" if neither.
func (m *Manifest) LabelsSigned() string {
	if m.Output.LabelsSHA256 != "" {
		return m.Output.LabelsSHA256
	}
	for _, f := range m.Files {
		if f.Name == m.Output.Labels {
			return f.SHA256
		}
	}
	return ""
}

func num(v any) (float64, bool) {
	switch x := v.(type) {
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case float64:
		return x, true
	case int:
		return float64(x), true
	}
	return 0, false
}

// ErrNotSigned is returned when a signature is required and missing.
var ErrNotSigned = errors.New("package is not signed by a trusted publisher")
