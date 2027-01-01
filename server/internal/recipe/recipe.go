// SPDX-License-Identifier: Apache-2.0

// Package recipe parses, validates and matches device recipes (schema 1, docs/RECIPES.md): a signed, per-device
// description of which node build, node config, model packages and tweaks work on a given device, and how to
// verify that they do.
package recipe

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"

	"kinherd.dev/hub/server/internal/signing"
)

// Recipe is a parsed recipe. Doc is the generic JSON tree it was parsed from (what the signature covers and what
// is sent to nodes); the typed fields are a validated view of it.
type Recipe struct {
	Schema        int                `json:"schema"`
	ID            string             `json:"id"`
	Version       int                `json:"version"`
	Title         string             `json:"title"`
	Match         Match              `json:"match"`
	Node          NodeSpec           `json:"node"`
	Prerequisites []Prerequisite     `json:"prerequisites"`
	Models        []ModelSpec        `json:"models"`
	Verify        *Verify            `json:"verify,omitempty"`
	KnownIssues   []string           `json:"knownIssues"`
	Author        string             `json:"author"`
	Signature     *signing.Signature `json:"signature,omitempty"`

	Doc map[string]any `json:"-"`
}

// Match selects devices; every specified field must match.
type Match struct {
	Manufacturer string     `json:"manufacturer,omitempty"`
	Model        string     `json:"model,omitempty"`
	SoC          StringList `json:"soc,omitempty"`
	OS           OSMatch    `json:"os,omitempty"`
	ABI          StringList `json:"abi,omitempty"`
	MinRAMMB     int        `json:"minRamMB,omitempty"`
	// MinDiskReadMBps is the slowest sequential read (MB/s) of the node's model volume the recipe allows (a model
	// used through mmap pages from disk). Hubs before this field reject recipes that have it.
	MinDiskReadMBps int `json:"minDiskReadMBps,omitempty"`
}

// OSMatch holds version constraints per OS family.
type OSMatch struct {
	Android string `json:"android,omitempty"`
	SDK     string `json:"sdk,omitempty"` // Android API level, e.g. ">=34"
	Linux   string `json:"linux,omitempty"`
	Mac     string `json:"mac,omitempty"`
}

func (o OSMatch) empty() bool { return o == OSMatch{} }

// NodeSpec is the node build and configuration the recipe needs.
type NodeSpec struct {
	Adapter string         `json:"adapter"`
	Flavor  string         `json:"flavor,omitempty"`
	Config  map[string]any `json:"config,omitempty"`
}

// Prerequisite is a manual step list (settings the user changes on the device).
type Prerequisite struct {
	ID    string   `json:"id"`
	Title string   `json:"title"`
	Steps []string `json:"steps"`
}

// ModelSpec is one model package to install and how to run it.
type ModelSpec struct {
	ID               string         `json:"id"`
	Version          Version        `json:"version"`
	Accelerators     []string       `json:"accelerators,omitempty"`
	NNAPIAccelerator string         `json:"nnapiAccelerator,omitempty"`
	Tweaks           map[string]any `json:"tweaks,omitempty"`
}

// Verify is the check the node runs after applying the recipe.
type Verify struct {
	Benchmark *VerifyBenchmark `json:"benchmark,omitempty"`
}

// VerifyBenchmark names the model to benchmark and the expected timings ("<40", "<=2000").
type VerifyBenchmark struct {
	Model  string            `json:"model"`
	Expect map[string]string `json:"expect"`
}

// StringList accepts a string or an array of strings.
type StringList []string

// UnmarshalJSON accepts "x" or ["x", …].
func (l *StringList) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*l = StringList{s}
		return nil
	}
	var a []string
	if err := json.Unmarshal(b, &a); err != nil {
		return errors.New("want a string or an array of strings")
	}
	*l = a
	return nil
}

// Version accepts a string or a number (YAML `version: 1`) and keeps it as a string.
type Version string

// UnmarshalJSON accepts "1.0.0" or 1.
func (v *Version) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*v = Version(s)
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(b, &n); err != nil {
		return errors.New("want a string or a number")
	}
	*v = Version(n.String())
	return nil
}

var (
	idRe       = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	nnapiRe    = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	versionRe  = regexp.MustCompile(`^[A-Za-z0-9._+-]{1,64}$`)
	adapters   = map[string]bool{"android": true, "linux": true, "mac": true}
	flavors    = map[string]bool{"litert2": true, "nnapi": true}
	accels     = map[string]bool{"gpu": true, "npu": true, "cpu": true}
	expectKeys = map[string]bool{"p50InvokeMs": true, "p95InvokeMs": true, "p50TotalMs": true, "p95TotalMs": true, "p50ms": true, "p95ms": true}
	tweakBool  = map[string]bool{"mmapModel": true, "allowFp16": true}
)

// MaxBytes is the largest recipe accepted.
const MaxBytes = 256 << 10

// Parse reads a recipe in YAML or JSON (JSON is valid YAML, but JSON input is decoded as JSON so numbers keep their
// exact form) and validates it. It does not check the signature.
func Parse(b []byte) (*Recipe, error) {
	if len(b) > MaxBytes {
		return nil, fmt.Errorf("recipe: larger than %d KB", MaxBytes>>10)
	}
	doc, err := DecodeDoc(b)
	if err != nil {
		return nil, err
	}
	return FromDoc(doc)
}

// DecodeDoc decodes YAML or JSON into the generic tree that the signature covers.
func DecodeDoc(b []byte) (map[string]any, error) {
	t := bytes.TrimSpace(b)
	var v any
	if len(t) > 0 && t[0] == '{' {
		var err error
		if v, err = signing.Decode(t); err != nil {
			return nil, fmt.Errorf("recipe: JSON: %w", err)
		}
	} else {
		var y any
		dec := yaml.NewDecoder(bytes.NewReader(b))
		if err := dec.Decode(&y); err != nil {
			return nil, fmt.Errorf("recipe: YAML: %w", err)
		}
		var extra any
		if dec.Decode(&extra) == nil {
			return nil, errors.New("recipe: YAML: only one document per file")
		}
		var err error
		if v, err = signing.Normalize(y); err != nil {
			return nil, fmt.Errorf("recipe: %w", err)
		}
	}
	doc, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("recipe: must be an object")
	}
	return doc, nil
}

// FromDoc validates a generic tree as a recipe.
func FromDoc(doc map[string]any) (*Recipe, error) {
	raw, err := signing.Canonical(doc)
	if err != nil {
		return nil, fmt.Errorf("recipe: %w", err)
	}
	var r Recipe
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("recipe: %w", err)
	}
	// The match block is decoded strictly: a typo there ("manufactuer") would otherwise widen the match.
	if m, ok := doc["match"]; ok {
		mb, _ := signing.Canonical(m)
		dec := json.NewDecoder(bytes.NewReader(mb))
		dec.DisallowUnknownFields()
		var strict Match
		if err := dec.Decode(&strict); err != nil {
			return nil, fmt.Errorf("recipe: match: %w", err)
		}
	}
	r.Doc = doc
	if err := r.Validate(); err != nil {
		return nil, err
	}
	return &r, nil
}

// Validate checks every field and reports all problems at once.
func (r *Recipe) Validate() error {
	var errs []string
	bad := func(f string, a ...any) { errs = append(errs, fmt.Sprintf(f, a...)) }
	if r.Schema != 1 {
		bad("schema: must be 1")
	}
	if !idRe.MatchString(r.ID) {
		bad("id: must match %s", idRe)
	}
	if r.Version < 1 {
		bad("version: an integer ≥ 1")
	}
	if strings.TrimSpace(r.Title) == "" || len(r.Title) > 200 {
		bad("title: required, at most 200 characters")
	}
	m := r.Match
	if m.Manufacturer == "" && m.Model == "" && len(m.SoC) == 0 && m.OS.empty() && len(m.ABI) == 0 && m.MinRAMMB == 0 && m.MinDiskReadMBps == 0 {
		bad("match: at least one field is required")
	}
	for name, c := range map[string]string{"android": m.OS.Android, "sdk": m.OS.SDK, "linux": m.OS.Linux, "mac": m.OS.Mac} {
		if c != "" {
			if _, err := ParseConstraint(c); err != nil {
				bad("match.os.%s: %v", name, err)
			}
		}
	}
	if m.MinRAMMB < 0 {
		bad("match.minRamMB: must be ≥ 0")
	}
	if m.MinDiskReadMBps < 0 {
		bad("match.minDiskReadMBps: must be ≥ 0")
	}
	if !adapters[r.Node.Adapter] {
		bad("node.adapter: android, linux or mac")
	}
	if r.Node.Flavor != "" && !flavors[r.Node.Flavor] {
		bad("node.flavor: litert2 or nnapi")
	}
	if r.Node.Flavor != "" && r.Node.Adapter != "android" {
		bad("node.flavor: only for adapter android")
	}
	for i, p := range r.Prerequisites {
		if !idRe.MatchString(p.ID) {
			bad("prerequisites[%d].id: must match %s", i, idRe)
		}
		if p.Title == "" {
			bad("prerequisites[%d].title: required", i)
		}
	}
	seen := map[string]bool{}
	for i, mo := range r.Models {
		if !idRe.MatchString(mo.ID) {
			bad("models[%d].id: must match %s", i, idRe)
		}
		if seen[mo.ID] {
			bad("models[%d].id: duplicate %s", i, mo.ID)
		}
		seen[mo.ID] = true
		if !versionRe.MatchString(string(mo.Version)) {
			bad("models[%d].version: required, [A-Za-z0-9._+-]{1,64}", i)
		}
		dup := map[string]bool{}
		for j, a := range mo.Accelerators {
			if !accels[a] || dup[a] {
				bad("models[%d].accelerators[%d]: gpu, npu or cpu, no duplicates", i, j)
			}
			dup[a] = true
		}
		if mo.NNAPIAccelerator != "" && !nnapiRe.MatchString(mo.NNAPIAccelerator) {
			bad("models[%d].nnapiAccelerator: must match %s", i, nnapiRe)
		}
		for k, v := range mo.Tweaks {
			switch {
			case tweakBool[k]:
				if _, ok := v.(bool); !ok {
					bad("models[%d].tweaks.%s: a boolean", i, k)
				}
			case k == "numThreads":
				n, ok := v.(float64)
				if !ok || n != float64(int(n)) || n < 1 || n > 64 {
					bad("models[%d].tweaks.numThreads: an integer 1..64", i)
				}
			}
		}
	}
	if r.Verify != nil && r.Verify.Benchmark != nil {
		vb := r.Verify.Benchmark
		if !seen[vb.Model] {
			bad("verify.benchmark.model: must be one of models[].id")
		}
		for k, v := range vb.Expect {
			if !expectKeys[k] {
				bad("verify.benchmark.expect.%s: unknown (p50InvokeMs, p95InvokeMs, p50TotalMs, p95TotalMs, p50ms, p95ms)", k)
				continue
			}
			if _, err := ParseExpect(v); err != nil {
				bad("verify.benchmark.expect.%s: %v", k, err)
			}
		}
	}
	if len(errs) > 0 {
		return errors.New("recipe: " + strings.Join(errs, "; "))
	}
	return nil
}

// CheckNew reports what an upload may not have although stored recipes may: a model version written as a number that
// is not a whole one. 1.10 is the number 1.1, and 2.0 is 2: other versions.
func (r *Recipe) CheckNew() error {
	models, _ := r.Doc["models"].([]any)
	for i, m := range models {
		m, _ := m.(map[string]any)
		switch v := m["version"].(type) {
		case json.Number:
			if !strings.ContainsAny(v.String(), ".eE") {
				continue
			}
		case float64: // from YAML, which reads whole numbers as integers
		default:
			continue
		}
		return fmt.Errorf("recipe: models[%d].version: write it in quotes; as a number it is %v", i, r.Models[i].Version)
	}
	return nil
}

// Canonical is the recipe document in canonical JSON (signature included when present): the stored form.
func (r *Recipe) Canonical() []byte {
	b, _ := signing.Canonical(r.Doc)
	return b
}

// KeyID is the signer's keyId, or "".
func (r *Recipe) KeyID() string {
	if r.Signature == nil {
		return ""
	}
	return r.Signature.KeyID
}
