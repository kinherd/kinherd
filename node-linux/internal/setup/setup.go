// SPDX-License-Identifier: Apache-2.0

// Package setup is what `kinherd-node up` uses to turn a paired machine into a serving chat node: it finds
// llama.cpp's llama-server and GGUF model files in the usual places and proposes config.json "llm" entries with
// defaults that fit the machine's RAM (docs/LLM.md, node-linux/README.md "Three commands").
package setup

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"kinherd.dev/hub/node-linux/internal/llm"
)

// Env is what detection looks at (the real machine, or a test's fake one).
type Env struct {
	Home     string
	DataDir  string // the node's data directory (~/.local/share/aigw-node)
	GOOS     string
	LookPath func(string) (string, error) // exec.LookPath
	Getenv   func(string) string
}

// LiveEnv is this machine.
func LiveEnv(home, dataDir, goos string) Env {
	return Env{Home: home, DataDir: dataDir, GOOS: goos, LookPath: exec.LookPath, Getenv: os.Getenv}
}

// LlamaServerCandidates are the places llama-server is looked for after $PATH (a systemd or launchd service does
// not see the login shell's PATH, so the absolute path found is what goes into config.json).
func (e Env) LlamaServerCandidates() []string {
	c := []string{
		filepath.Join(e.Home, ".local", "bin", "llama-server"),
		filepath.Join(e.Home, "llama.cpp", "build", "bin", "llama-server"),
		filepath.Join(e.Home, "src", "llama.cpp", "build", "bin", "llama-server"),
		"/usr/local/bin/llama-server",
		"/usr/bin/llama-server",
	}
	if e.GOOS == "darwin" {
		c = append([]string{"/opt/homebrew/bin/llama-server"}, c...)
	} else {
		c = append(c, "/home/linuxbrew/.linuxbrew/bin/llama-server", "/snap/bin/llama-server")
	}
	return c
}

// FindLlamaServer returns the absolute path of a llama-server executable, or "".
func (e Env) FindLlamaServer() string {
	if e.LookPath != nil {
		if p, err := e.LookPath("llama-server"); err == nil {
			if a, err := filepath.Abs(p); err == nil && executable(a) {
				return a
			}
		}
	}
	for _, p := range e.LlamaServerCandidates() {
		if executable(p) {
			return p
		}
	}
	return ""
}

func executable(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular() && st.Mode().Perm()&0o111 != 0
}

// ModelDirs are the directories searched for GGUF files: the node's own gguf/ directory, llama.cpp's download
// cache (llama-server -hf), the Hugging Face hub cache, LM Studio's models and ~/models.
func (e Env) ModelDirs() []string {
	get := e.Getenv
	if get == nil {
		get = func(string) string { return "" }
	}
	var d []string
	add := func(p string) {
		if p != "" && !contains(d, p) {
			d = append(d, p)
		}
	}
	add(filepath.Join(e.DataDir, "gguf"))
	add(get("LLAMA_CACHE"))
	if e.GOOS == "darwin" {
		add(filepath.Join(e.Home, "Library", "Caches", "llama.cpp"))
	}
	cache := get("XDG_CACHE_HOME")
	if !filepath.IsAbs(cache) {
		cache = filepath.Join(e.Home, ".cache")
	}
	add(filepath.Join(cache, "llama.cpp"))
	if h := get("HF_HUB_CACHE"); h != "" {
		add(h)
	} else if h := get("HF_HOME"); h != "" {
		add(filepath.Join(h, "hub"))
	} else {
		add(filepath.Join(cache, "huggingface", "hub"))
	}
	add(filepath.Join(e.Home, ".lmstudio", "models"))
	add(filepath.Join(e.Home, "models"))
	return d
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// Candidate is a GGUF model file.
type Candidate struct {
	Path string
	Size int64 // bytes (of every shard of a split model)
}

// MinModelBytes skips files too small to be a chat model (llama.cpp's vocabulary-only test GGUFs, LoRA adapters).
const MinModelBytes = 50 << 20

var shard = regexp.MustCompile(`-(\d{5})-of-(\d{5})\.gguf$`)

// maxDepth bounds the walk below each directory (the Hugging Face cache is models--org--repo/snapshots/<rev>/f).
const maxDepth = 5

// FindGGUF lists the GGUF model files in dirs, largest first. Projector files (mmproj) are left out (a vision
// model needs its own mmproj: docs/LLM.md), so are files under MinModelBytes; a split model is listed once, by
// its first shard (llama-server loads the rest), with the size of all shards.
func FindGGUF(dirs []string) []Candidate {
	seen := map[string]bool{}
	var out []Candidate
	for _, root := range dirs {
		root = filepath.Clean(root)
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				if d != nil && d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				if path != root && (strings.HasPrefix(d.Name(), ".") || strings.Count(strings.TrimPrefix(path, root), string(filepath.Separator)) > maxDepth) {
					return fs.SkipDir
				}
				return nil
			}
			name := strings.ToLower(d.Name())
			if !strings.HasSuffix(name, ".gguf") || strings.Contains(name, "mmproj") || strings.HasPrefix(name, "ggml-vocab") {
				return nil
			}
			if m := shard.FindStringSubmatch(name); m != nil && m[1] != "00001" {
				return nil
			}
			size := modelSize(path)
			if size < MinModelBytes {
				return nil
			}
			key := path
			if r, err := filepath.EvalSymlinks(path); err == nil {
				key = r
			}
			if seen[key] {
				return nil
			}
			seen[key] = true
			out = append(out, Candidate{Path: path, Size: size})
			return nil
		})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Size > out[j].Size })
	return out
}

// modelSize is the size of a model file, of every shard when path is the first of a split model; 0 when it (or a
// shard) is missing.
func modelSize(path string) int64 {
	if m := shard.FindStringSubmatch(strings.ToLower(path)); m != nil && m[1] == "00001" {
		return shardsSize(path, m[2])
	}
	if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() { // follows the HF cache's symlinks
		return st.Size()
	}
	return 0
}

func shardsSize(first, of string) int64 {
	var n int64
	base := first[:len(first)-len("00001-of-"+of+".gguf")]
	var count int
	fmt.Sscanf(of, "%d", &count)
	for i := 1; i <= count; i++ {
		st, err := os.Stat(fmt.Sprintf("%s%05d-of-%s.gguf", base, i, of))
		if err != nil {
			return 0 // incomplete download
		}
		n += st.Size()
	}
	return n
}

// Machine is what the defaults depend on.
type Machine struct {
	RAMMB  int
	GOOS   string
	GOARCH string
}

// Fits reports whether a model of size bytes leaves the owner most of the machine: the weights plus the KV cache
// and llama-server itself, with one slot, must stay within half of the RAM (the node is a guest; docs/LLM.md).
func (m Machine) Fits(size int64) bool {
	return m.fits(size, m.contextSize())
}

func (m Machine) fits(size int64, ctx int) bool {
	return m.RAMMB > 0 && memoryMB(size, ctx) <= m.RAMMB/2
}

// contextSize is the context of one conversation.
func (m Machine) contextSize() int {
	switch {
	case m.RAMMB >= 32*1024:
		return 16384
	case m.RAMMB >= 12*1024:
		return 8192
	default:
		return 4096
	}
}

// parallel is the slot count for a model of size bytes: 2 from 16 GB when it still fits with a whole context for each
// slot, else 1 (llama-server divides --ctx-size by its slots).
func (m Machine) parallel(size int64) int {
	if m.RAMMB >= 16*1024 && m.fits(size, 2*m.contextSize()) {
		return 2
	}
	return 1
}

// memoryMB estimates llama-server's resident memory: the weights, about 0.1 GB of KV cache per 1k tokens of
// context for the small models a guest node runs, and 256 MB for the server itself.
func memoryMB(size int64, ctx int) int {
	return int(size>>20) + ctx/1024*100 + 256
}

// TotalMemoryMB adds up the memory of the chat models the node starts (entries with a url run elsewhere): memoryMB,
// or the estimate from the file and context when an entry has none. n is how many there are.
func TotalMemoryMB(list []llm.Config) (mb, n int) {
	for _, c := range list {
		if c.URL != "" {
			continue
		}
		n++
		if c.MemoryMB > 0 {
			mb += c.MemoryMB
			continue
		}
		ctx := c.ContextSize
		if ctx == 0 {
			ctx = 4096
		}
		mb += memoryMB(modelSize(c.Model), ctx)
	}
	return mb, n
}

var notID = regexp.MustCompile(`[^a-z0-9._-]+`)

// ModelID derives a hub model id from a GGUF file name ("Qwen2.5-1.5B-Instruct-Q4_K_M.gguf" →
// "qwen2.5-1.5b-instruct-q4_k_m"), unique among taken.
func ModelID(path string, taken map[string]bool) string {
	base := strings.ToLower(filepath.Base(path))
	base = shard.ReplaceAllString(base, "")
	base = strings.TrimSuffix(base, ".gguf")
	id := strings.Trim(notID.ReplaceAllString(base, "-"), "-._")
	if id == "" {
		id = "model"
	}
	if len(id) > 60 {
		id = strings.Trim(id[:60], "-._")
	}
	out := id
	for i := 2; taken[out]; i++ {
		out = fmt.Sprintf("%s-%d", id, i)
	}
	return out
}

// Propose is the llm entry `kinherd-node up` adds for c: an id from the file name, the absolute llama-server path,
// a slot count and a whole context for each slot from the RAM, the whole model on the GPU on Apple Silicon (Metal; elsewhere
// llama.cpp's own default), --jinja so the model's chat template handles tool calls, and the estimated memory.
// Nothing about the guest policy: keepLoadedWhenPaused stays off, so a paused node gives the memory back.
func (m Machine) Propose(c Candidate, binary string, taken map[string]bool) llm.Config {
	slots := m.parallel(c.Size)
	ctx := slots * m.contextSize()
	cfg := llm.Config{
		ID:          ModelID(c.Path, taken),
		Model:       c.Path,
		Binary:      binary,
		ContextSize: ctx,
		Parallel:    slots,
		Args:        []string{"--jinja"},
		Name:        strings.TrimSuffix(shard.ReplaceAllString(filepath.Base(c.Path), ".gguf"), ".gguf"),
		MemoryMB:    memoryMB(c.Size, ctx),
	}
	if m.GOOS == "darwin" && m.GOARCH == "arm64" {
		all := 99
		cfg.GPULayers = &all
	}
	return cfg
}

// Pin writes the digests of cfg's model (every shard), mmproj, llama-server and its libraries into cfg, so
// config.json pins the files as they are now (docs/LLM.md, "Pinning"); pinFile, the node's pin file, also records
// them so the first start does not hash them again.
func Pin(cfg *llm.Config, pinFile string) error {
	bin, err := cfg.ResolveBinary()
	if err != nil {
		return err
	}
	p, err := llm.PinNow(*cfg, bin, pinFile)
	if err != nil {
		return fmt.Errorf("pinning %s: %w", cfg.ID, err)
	}
	cfg.SHA256, cfg.MMProjSHA256, cfg.DraftSHA256, cfg.LoraSHA256, cfg.BinarySHA256, cfg.LibrarySHA256 = p.Model, p.MMProj, p.Draft, p.Lora, p.Binary, p.Libraries
	return nil
}

// Best is the largest candidate that fits the machine, or false.
func (m Machine) Best(cs []Candidate) (Candidate, bool) {
	for _, c := range cs { // largest first
		if m.Fits(c.Size) {
			return c, true
		}
	}
	return Candidate{}, false
}
