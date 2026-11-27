// SPDX-License-Identifier: Apache-2.0

// Package llm runs chat (LLM) models for the node: llama.cpp's llama-server as a managed subprocess for a GGUF
// model, health-checked and restarted when it crashes, reached over its OpenAI-compatible API on localhost
// (docs/LLM.md). Answers and streamed chunks go back to the hub as described in docs/NODE_PROTOCOL.md, "Chat models
// and streaming".
package llm

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// modelID is the hub's model id syntax (docs/MODEL_PACKAGE.md).
var modelID = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// Config is one chat model in config.json "llm".
type Config struct {
	// ID is the model id the hub and its clients use ("qwen2.5-1.5b-instruct").
	ID string `json:"id"`
	// Model is the path of the GGUF file (of a split GGUF its first shard, "…-00001-of-0000N.gguf").
	Model string `json:"model,omitempty"`
	// SHA256 pins the model: the digest of the file, or of every shard of a split GGUF in order. Without it the
	// node pins the file on first use (pin.go).
	SHA256 Hashes `json:"sha256,omitempty"`
	// Binary is the llama-server executable (default "llama-server" on $PATH); BinarySHA256 pins it. With
	// BinarySHA256, LibrarySHA256 pins the shared libraries and backend plugins next to it (file name → digest),
	// and is the whole set: a library that is missing from it, or listed but gone, is refused.
	Binary        string            `json:"binary,omitempty"`
	BinarySHA256  string            `json:"binarySha256,omitempty"`
	LibrarySHA256 map[string]string `json:"librarySha256,omitempty"`
	// Runtime names where the pinned binary comes from ("PrismML-Eng/llama.cpp@prism-b12178-03ec600"), for the
	// status and proof records; it needs binarySha256 (the digest is what is checked; this is a label).
	Runtime string `json:"runtime,omitempty"`
	// Env are environment variables for llama-server: only the exact pairs of allowedEnv, and only with a pinned
	// binary (binary and binarySha256), since they switch on code paths of a particular build (docs/LLM.md,
	// "llama-server's environment").
	Env map[string]string `json:"env,omitempty"`
	// Draft is the draft (MTP head) GGUF for speculative decoding with --spec-type draft-mtp; the node passes it
	// as -md. DraftSHA256 pins it.
	Draft       string `json:"draft,omitempty"`
	DraftSHA256 string `json:"draftSha256,omitempty"`
	// Lora is a LoRA adapter GGUF applied to the model; the node passes it as --lora-scaled <file>:<scale> (the
	// only way an adapter gets in: args refuse every adapter flag). LoraSHA256 pins it; LoraScale is its scale
	// (0: 1), at most 2.
	Lora       string  `json:"lora,omitempty"`
	LoraSHA256 string  `json:"loraSha256,omitempty"`
	LoraScale  float64 `json:"loraScale,omitempty"`
	// MMProj is the multimodal projector GGUF of a vision model; with it the model takes image_url parts.
	// MMProjSHA256 pins it.
	MMProj       string `json:"mmproj,omitempty"`
	MMProjSHA256 string `json:"mmprojSha256,omitempty"`
	// Vision marks a model that takes images without MMProj (an external URL server).
	Vision bool `json:"vision,omitempty"`
	// ContextSize is llama-server -c (default 4096); Parallel its -np slots (default 1), which is also how many
	// requests this node runs at once on the model.
	ContextSize int `json:"contextSize,omitempty"`
	Parallel    int `json:"parallel,omitempty"`
	// Threads is -t (0: llama.cpp's default); GPULayers -ngl (nil: llama.cpp's default, 0 = CPU only).
	Threads   int  `json:"threads,omitempty"`
	GPULayers *int `json:"gpuLayers,omitempty"`
	// Tools turns on tool calling (OpenAI tools / tool_calls): llama-server gets --jinja, so it formats tools
	// with the model's chat template and parses the model's tool calls (docs/LLM.md, "Tool calls").
	Tools bool `json:"tools,omitempty"`
	// Args are extra llama-server arguments, appended last. Only the flags in allowedArgs are accepted (args.go).
	Args []string `json:"args,omitempty"`
	// Port is the localhost port (0: a free one at each start).
	Port int `json:"port,omitempty"`
	// URL uses an OpenAI-compatible server that is already running (http://127.0.0.1:8080) instead of starting
	// llama-server; the node only health-checks it. Only loopback URLs are accepted.
	URL string `json:"url,omitempty"`
	// Name and Version are shown on the hub; MemoryMB is advertised (it is not part of memoryLimitMB: the model
	// runs in its own process).
	Name     string `json:"name,omitempty"`
	Version  string `json:"version,omitempty"`
	MemoryMB int    `json:"memoryMB,omitempty"`
	// MaxTokens caps max_tokens of one request (default 4096; requests without one get it).
	MaxTokens int `json:"maxTokens,omitempty"`
	// StartTimeoutSec bounds loading the model (default 300); RequestTimeoutSec one chat request (default 600).
	StartTimeoutSec   int `json:"startTimeoutSec,omitempty"`
	RequestTimeoutSec int `json:"requestTimeoutSec,omitempty"`
	// KeepLoadedWhenPaused keeps llama-server (and the model's memory) while the guest policy pauses the node.
	// Default false: a paused node stops it, so the owner gets the RAM back, and starts it again on resume.
	KeepLoadedWhenPaused bool `json:"keepLoadedWhenPaused,omitempty"`
	// Sandbox is how llama-server is contained: "auto" (the default: the best sandbox available, a warning
	// without one), "require" (refuse to start without one) or "off" (docs/LLM.md, "Sandbox").
	Sandbox string `json:"sandbox,omitempty"`
	// MemoryMaxMB caps llama-server's memory in its own systemd unit or scope (Linux with a user manager; default
	// 6144). The node's own service has its own cap (nodeMemoryMaxMB).
	MemoryMaxMB int `json:"memoryMaxMB,omitempty"`
	// SandboxReadPaths are more paths a Linux sandbox shows read-only, for GPU runtimes or drivers outside the
	// places the node derives (docs/LLM.md, "Sandbox"): absolute, existing directories or files.
	SandboxReadPaths []string `json:"sandboxReadPaths,omitempty"`
}

// Check validates c.
func (c Config) Check() error {
	if !modelID.MatchString(c.ID) {
		return fmt.Errorf("llm id %q: lower-case letters, digits, '.', '_', '-' (at most 64)", c.ID)
	}
	if c.MaxTokens < 0 {
		return errors.New("llm " + c.ID + ": negative maxTokens")
	}
	switch c.Sandbox {
	case "", SandboxAuto, SandboxRequire, SandboxOff:
	default:
		return fmt.Errorf("llm %s: sandbox %q: auto, require or off", c.ID, c.Sandbox)
	}
	for _, p := range c.SandboxReadPaths {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p || p == "/" {
			return fmt.Errorf("llm %s: sandboxReadPaths %q: an absolute, clean path other than /", c.ID, p)
		}
	}
	if c.URL != "" && (c.Draft != "" || len(c.Env) > 0 || c.Lora != "" || c.LoraSHA256 != "" || c.LoraScale != 0) {
		return fmt.Errorf("llm %s: draft, lora and env are for a llama-server the node starts, not a url model", c.ID)
	}
	if c.URL != "" {
		if !loopbackURL(c.URL) {
			return fmt.Errorf("llm %s: url must be http://127.0.0.1:<port>, http://[::1]:<port> or http://localhost:<port> (path empty or /v1)", c.ID)
		}
		return nil
	}
	if err := c.checkArgs(); err != nil {
		return err
	}
	hs := append(append([]string{}, c.SHA256...), c.MMProjSHA256, c.DraftSHA256, c.LoraSHA256, c.BinarySHA256)
	for _, h := range c.LibrarySHA256 {
		hs = append(hs, h)
	}
	for _, h := range hs {
		if h != "" && !hexSHA.MatchString(h) {
			return fmt.Errorf("llm %s: sha256 %q: 64 lower-case hex digits", c.ID, h)
		}
	}
	if n := len(ModelFiles(c.Model)); len(c.SHA256) > 0 && len(c.SHA256) != n {
		return fmt.Errorf("llm %s: sha256 has %d digest(s), but the model has %d file(s)", c.ID, len(c.SHA256), n)
	}
	if len(c.LibrarySHA256) > 0 && c.BinarySHA256 == "" {
		return fmt.Errorf("llm %s: librarySha256 without binarySha256", c.ID)
	}
	if c.MMProjSHA256 != "" && c.MMProj == "" {
		return fmt.Errorf("llm %s: mmprojSha256 without mmproj", c.ID)
	}
	if c.DraftSHA256 != "" && c.Draft == "" {
		return fmt.Errorf("llm %s: draftSha256 without draft", c.ID)
	}
	if n := c.specTypeCount(); n > 1 {
		return fmt.Errorf("llm %s: args: --spec-type given %d times (llama-server would combine them); give it once", c.ID, n)
	}
	if c.Draft != "" && shardRe.MatchString(c.Draft) {
		return fmt.Errorf("llm %s: draft %q: a split GGUF is not supported as a draft (only one file is pinned); merge it into one file", c.ID, c.Draft)
	}
	if c.Draft != "" && c.SpecType() != "draft-mtp" {
		return fmt.Errorf("llm %s: draft needs \"--spec-type\", \"draft-mtp\" in args (other draft types are not allowed)", c.ID)
	}
	if err := c.checkLora(); err != nil {
		return err
	}
	if err := c.checkEnv(); err != nil {
		return err
	}
	if c.Runtime != "" {
		if !runtimeRe.MatchString(c.Runtime) {
			return fmt.Errorf("llm %s: runtime %q: at most 128 of letters, digits and . _ - / @ + :", c.ID, c.Runtime)
		}
		if c.BinarySHA256 == "" {
			return fmt.Errorf("llm %s: runtime names a pinned binary: it needs binarySha256", c.ID)
		}
	}
	if c.Model == "" {
		return fmt.Errorf("llm %s: model (the .gguf path) or url is required", c.ID)
	}
	if c.Parallel < 0 || c.ContextSize < 0 || c.Port < 0 || c.Port > 65535 || c.MemoryMaxMB < 0 || c.MemoryMB < 0 {
		return errors.New("llm " + c.ID + ": negative parallel, contextSize, port, memoryMB or memoryMaxMB")
	}
	if c.MemoryMB > maxMemoryMB || c.MemoryMaxMB > maxMemoryMB {
		return fmt.Errorf("llm %s: memoryMB and memoryMaxMB: at most %d (16 TiB)", c.ID, maxMemoryMB)
	}
	return nil
}

// minLoraScale and maxLoraScale bound loraScale: llama.cpp parses it as a float (a tiny value fails its start)
// and past 2 an adapter overrides the model.
const (
	minLoraScale = 0.01
	maxLoraScale = 2
)

// checkLora checks the lora fields: a pinned file needs a file, a scale needs a file, the scale is in (0, 2], one
// unsplit file, and a path llama-server's FNAME:SCALE,... list parses as exactly this one file.
func (c Config) checkLora() error {
	switch {
	case c.Lora == "" && (c.LoraSHA256 != "" || c.LoraScale != 0):
		return fmt.Errorf("llm %s: loraSha256 and loraScale without lora", c.ID)
	case c.Lora == "":
		return nil
	case c.LoraScale != 0 && !(c.LoraScale >= minLoraScale && c.LoraScale <= maxLoraScale):
		return fmt.Errorf("llm %s: loraScale %v: %v to %d (0 or unset: 1)", c.ID, c.LoraScale, minLoraScale, maxLoraScale)
	case shardRe.MatchString(c.Lora):
		return fmt.Errorf("llm %s: lora %q: a split GGUF is not supported as an adapter (only one file is pinned); merge it into one file", c.ID, c.Lora)
	}
	return loraPathOK(c.ID, c.Lora)
}

// loraPathOK refuses a lora path llama-server would not read as one file: its --lora-scaled value is a list
// FNAME:SCALE,... split at ',' and ':'.
func loraPathOK(id, path string) error {
	if strings.ContainsAny(path, ",:") || strings.TrimSpace(path) != path {
		return fmt.Errorf("llm %s: lora %q: the path must not contain ',' or ':' or begin or end with a space (llama-server reads FNAME:SCALE,...)", id, path)
	}
	return nil
}

// loraScale is the scale the node passes for the adapter (default 1).
func (c Config) loraScale() float64 {
	if c.LoraScale == 0 {
		return 1
	}
	return c.LoraScale
}

// loraArg is --lora-scaled's value for file: FNAME:SCALE, the scale in its shortest form ("0.75", "1").
func (c Config) loraArg(file string) string {
	return file + ":" + strconv.FormatFloat(c.loraScale(), 'g', -1, 64)
}

// maxMemoryMB bounds memoryMB and memoryMaxMB (16 TiB): larger values are typing errors, and the cap's
// arithmetic stays far from overflow.
const maxMemoryMB = 16 << 20

var runtimeRe = regexp.MustCompile(`^[A-Za-z0-9._/@+:-]{1,128}$`)

// allowedEnv are the only environment pairs llm[].env may set, each with its one value: the PrismML llama.cpp
// fork's Metal kernels for PQ2_0 and its lean MTP prefill (docs/LLM.md, "llama-server's environment").
var allowedEnv = map[string]string{
	"GGML_METAL_PQ2_COEF":      "1",
	"LLAMA_MTP_PREFILL_LEAN":   "1",
	"GGML_METAL_SSM_CONV_ROWS": "1",
}

// checkEnv refuses every env pair that is not in allowedEnv, and env without a pinned binary.
func (c Config) checkEnv() error {
	if len(c.Env) == 0 {
		return nil
	}
	if c.Binary == "" || c.BinarySHA256 == "" {
		return fmt.Errorf("llm %s: env needs a pinned binary (binary and binarySha256)", c.ID)
	}
	for _, k := range slices.Sorted(maps.Keys(c.Env)) {
		want, ok := allowedEnv[k]
		switch {
		case !ok:
			return fmt.Errorf("llm %s: env %s is not allowed (only %s, docs/LLM.md)", c.ID, k, strings.Join(slices.Sorted(maps.Keys(allowedEnv)), ", "))
		case c.Env[k] != want:
			return fmt.Errorf("llm %s: env %s: only the value %q is allowed", c.ID, k, want)
		}
	}
	return nil
}

// EnvPairs are c's env as sorted KEY=VALUE pairs (nil without env).
func (c Config) EnvPairs() []string {
	var out []string
	for _, k := range slices.Sorted(maps.Keys(c.Env)) {
		out = append(out, k+"="+c.Env[k])
	}
	return out
}

// loopbackURL accepts http://<loopback>:<port> with an empty or /v1 path and nothing else (no user info, query or
// fragment), so the node never sends requests anywhere but this machine.
func loopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" || u.Port() == "" {
		return false
	}
	if p := strings.TrimSuffix(u.Path, "/"); p != "" && p != "/v1" {
		return false
	}
	h := u.Hostname()
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func (c Config) maxTokens() int64 {
	if c.MaxTokens > 0 {
		return int64(c.MaxTokens)
	}
	return 4096
}

func (c Config) parallel() int { return max(c.Parallel, 1) }

func (c Config) vision() bool { return c.Vision || c.MMProj != "" }

func (c Config) binary() string {
	if c.Binary == "" {
		return "llama-server"
	}
	return c.Binary
}

// args are llama-server's arguments for port.
func (c Config) args(port int) []string {
	ctx := c.ContextSize
	if ctx == 0 {
		ctx = 4096
	}
	a := []string{"--model", c.Model, "--host", "127.0.0.1", "--port", fmt.Sprint(port), "--alias", c.ID,
		"--ctx-size", fmt.Sprint(ctx), "--parallel", fmt.Sprint(c.parallel()), "--no-webui"}
	if c.Threads > 0 {
		a = append(a, "--threads", fmt.Sprint(c.Threads))
	}
	if c.GPULayers != nil {
		a = append(a, "--n-gpu-layers", fmt.Sprint(*c.GPULayers))
	}
	if c.MMProj != "" {
		a = append(a, "--mmproj", c.MMProj)
	}
	if c.Draft != "" {
		a = append(a, "-md", c.Draft)
		// the draft's layers go where the model's do, unless args say otherwise (llama.cpp's own default is auto)
		if c.GPULayers != nil && !c.hasArg("--gpu-layers-draft") {
			a = append(a, "--gpu-layers-draft", fmt.Sprint(*c.GPULayers))
		}
	}
	if c.Lora != "" {
		a = append(a, "--lora-scaled", c.loraArg(c.Lora))
	}
	if c.Tools && !slices.Contains(c.Args, "--jinja") {
		a = append(a, "--jinja")
	}
	return append(a, c.launchArgs()...)
}

// LaunchArgv is the command line the node renders for this model, in a form that is the same on every machine:
// the binary and the --model / --mmproj / -md / --lora-scaled files cut to their file names (the lora's scale
// stays) and the port as 0, after the sorted
// env pairs (KEY=VALUE, as a shell writes them; none without env, so such a launch keeps its hash). Its SHA-256 is
// a proof record's launchSha256 (docs/RECIPES.md, "Chat recipe gates"). Nil for a url model, which the node does
// not start.
func (c Config) LaunchArgv() []string {
	if c.URL != "" {
		return nil
	}
	a := c.args(0)
	for i := 0; i+1 < len(a); i++ {
		switch a[i] {
		case "--model", "--mmproj", "-md":
			a[i+1] = filepath.Base(a[i+1])
		case "--lora-scaled":
			a[i+1] = c.loraArg(filepath.Base(c.Lora))
		}
	}
	return append(append(c.EnvPairs(), filepath.Base(c.binary())), a...)
}

// BackendFromLog names the llama.cpp backend from llama-server's start-up output ("llama.cpp-metal",
// "llama.cpp-cuda", …), "" when the output does not say.
func BackendFromLog(line string) string {
	l := strings.ToLower(line)
	for _, b := range []struct{ key, name string }{
		{"ggml_metal", "metal"}, {"metal_init", "metal"}, {"ggml_cuda", "cuda"}, {"cuda0", "cuda"}, {"ggml_vulkan", "vulkan"},
		{"rocm", "rocm"}, {"ggml_hip", "rocm"}, {"ggml_sycl", "sycl"}, {"ggml_opencl", "opencl"},
	} {
		if strings.Contains(l, b.key) {
			return "llama.cpp-" + b.name
		}
	}
	return ""
}
