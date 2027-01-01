// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestSpecArgs(t *testing.T) {
	ok := [][]string{
		{"--spec-type", "none"}, {"--spec-type", "ngram-mod"}, {"--spec-type=draft-mtp"}, {"--spec_type", "ngram-mod"},
		{"--spec-type", "ngram-mod", "--spec-ngram-mod-n-min", "48", "--spec-ngram-mod-n-max", "64", "--spec-ngram-mod-n-match", "24"},
		{"--spec-ngram-mod-n-min", "1"}, {"--spec-ngram-mod-n-max=1024"},
		{"--spec-type", "draft-mtp", "--spec-draft-n-min", "0", "--spec-draft-n-max", "1", "--spec-draft-p-min", "0.6"},
		{"--spec-draft-n-max", "64"}, {"--spec-draft-p-min", "0"}, {"--spec-draft-p-min", "1"}, {"--draft-p-min", "0.75"},
		{"-ngld", "99"}, {"--gpu-layers-draft", "0"}, {"--n-gpu-layers-draft=auto"}, {"--spec-draft-ngl", "all"}, {"-ngld", "1000"},
	}
	for _, a := range ok {
		if err := (Config{ID: "m", Model: "/m.gguf", Args: a}).Check(); err != nil {
			t.Errorf("%q refused: %v", a, err)
		}
	}
	bad := [][]string{
		// types that read or write files or load weights nothing pins, lists, unknown ones
		{"--spec-type", "ngram-cache"}, {"--spec-type", "draft"}, {"--spec-type", "draft-simple"}, {"--spec-type", "draft-eagle3"},
		{"--spec-type", "eagle3"}, {"--spec-type", "draft-dflash"}, {"--spec-type", "dflash"}, {"--spec-type", "draft-dspark"},
		{"--spec-type", "dspark"}, {"--spec-type", "ngram-simple"}, {"--spec-type", "ngram-map-k"}, {"--spec-type", "ngram-map-k4v"},
		{"--spec-type", "ngram-mod,draft-mtp"}, {"--spec-type", "NGRAM-MOD"}, {"--spec-type", ""}, {"--spec-type"},
		// out of bounds or not a number
		{"--spec-ngram-mod-n-min", "0"}, {"--spec-ngram-mod-n-max", "1025"}, {"--spec-ngram-mod-n-match", "2.5"},
		{"--spec-ngram-mod-n-match", "x"}, {"--spec-draft-n-min", "-1"}, {"--spec-draft-n-min", "65"}, {"--spec-draft-n-max", "0"},
		{"--spec-draft-n-max", "1e1"}, {"--spec-draft-p-min", "1.5"}, {"--spec-draft-p-min", "-0.1"}, {"--spec-draft-p-min", "NaN"},
		{"-ngld", "-1"}, {"-ngld", "1001"}, {"--gpu-layers-draft", "max"}, {"-ngld", "auto,all"},
		// other weights, downloads, files and removed flags
		{"-md", "/d.gguf"}, {"--model-draft", "/d.gguf"}, {"--spec-draft-model=/d.gguf"}, {"-hfd", "org/repo"},
		{"--hf-repo-draft", "org/repo"}, {"--spec-draft-hf", "org/repo"}, {"-hfrd", "org/repo"}, {"--draft-max", "4"},
		{"--draft-min", "1"}, {"--spec-default"}, {"-ctkd", "q8_0"}, {"--spec-draft-override-tensor", "x=CPU"},
		{"--spec-ngram-simple-size-n", "12"}, {"--spec-synth-rates", "0.5"}, {"--lookup-cache-static", "/c"},
		{"--lookup-cache-dynamic", "/c"}, {"-lcd", "/c"},
		// repeated: llama-server combines repeats into a list
		{"--spec-type", "ngram-mod", "--spec-type", "draft-mtp"}, {"--spec_type", "none", "--spec-type=none"},
	}
	for _, a := range bad {
		if err := (Config{ID: "m", Model: "/m.gguf", Args: a}).Check(); err == nil {
			t.Errorf("%q accepted", a)
		}
	}
	err := (Config{ID: "m", Model: "/m.gguf", Args: []string{"-md", "/d.gguf"}}).Check()
	if err == nil || !strings.Contains(err.Error(), `"draft" key`) {
		t.Errorf("-md: %v", err)
	}
	for args, want := range map[string]string{"": "none", "--spec-type none": "none", "--spec-type ngram-mod": "ngram-mod",
		"--spec-type=draft-mtp": "draft-mtp", "--spec_type ngram-mod": "ngram-mod"} {
		c := Config{ID: "m", Model: "/m.gguf", Args: strings.Fields(args)}
		if got := c.SpecType(); got != want {
			t.Errorf("%q: spec type %q, want %q", args, got, want)
		}
	}
}

func TestDraftCheck(t *testing.T) {
	mtp := []string{"--spec-type", "draft-mtp"}
	h := digest("d")
	for name, c := range map[string]Config{
		"draft without spec type": {Draft: "/d.gguf"},
		"draft with ngram-mod":    {Draft: "/d.gguf", Args: []string{"--spec-type", "ngram-mod"}},
		"draft with none":         {Draft: "/d.gguf", Args: []string{"--spec-type", "none"}},
		"draftSha256 alone":       {DraftSHA256: h, Args: mtp},
		"bad draftSha256":         {Draft: "/d.gguf", DraftSHA256: "abc", Args: mtp},
		"url with draft":          {URL: "http://127.0.0.1:8080", Draft: "/d.gguf", Args: mtp},
		"split draft":             {Draft: "/mtp-00001-of-00002.gguf", Args: mtp},
		"split draft shard 2":     {Draft: "/mtp-00002-of-00002.gguf", Args: mtp},
	} {
		c.ID = "m"
		if c.URL == "" {
			c.Model = "/m.gguf"
		}
		if err := c.Check(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := (Config{ID: "m", Model: "/m.gguf", Draft: "/d.gguf", DraftSHA256: h, Args: mtp}).Check(); err != nil {
		t.Fatal(err)
	}
	if err := (Config{ID: "m", Model: "/m.gguf", Args: mtp}).Check(); err != nil { // the head inside the model
		t.Fatal(err)
	}
}

func TestEnvCheck(t *testing.T) {
	bin, h := "/opt/prism/llama-server", digest("binary")
	all := map[string]string{"GGML_METAL_PQ2_COEF": "1", "LLAMA_MTP_PREFILL_LEAN": "1", "GGML_METAL_SSM_CONV_ROWS": "1"}
	if err := (Config{ID: "m", Model: "/m.gguf", Binary: bin, BinarySHA256: h, Env: all}).Check(); err != nil {
		t.Fatal(err)
	}
	for k := range all {
		if err := (Config{ID: "m", Model: "/m.gguf", Binary: bin, BinarySHA256: h, Env: map[string]string{k: "1"}}).Check(); err != nil {
			t.Errorf("%s=1 refused: %v", k, err)
		}
	}
	for name, c := range map[string]Config{
		"no binarySha256":  {Binary: bin, Env: map[string]string{"GGML_METAL_PQ2_COEF": "1"}},
		"no binary":        {BinarySHA256: h, Env: map[string]string{"GGML_METAL_PQ2_COEF": "1"}},
		"other value":      {Binary: bin, BinarySHA256: h, Env: map[string]string{"GGML_METAL_PQ2_COEF": "0"}},
		"value with space": {Binary: bin, BinarySHA256: h, Env: map[string]string{"GGML_METAL_PQ2_COEF": "1 "}},
		"empty value":      {Binary: bin, BinarySHA256: h, Env: map[string]string{"LLAMA_MTP_PREFILL_LEAN": ""}},
		"lower case key":   {Binary: bin, BinarySHA256: h, Env: map[string]string{"ggml_metal_pq2_coef": "1"}},
		"LLAMA_ARG":        {Binary: bin, BinarySHA256: h, Env: map[string]string{"LLAMA_ARG_MODEL_DRAFT": "/d.gguf"}},
		"LD_PRELOAD":       {Binary: bin, BinarySHA256: h, Env: map[string]string{"LD_PRELOAD": "/x.so"}},
		"DYLD":             {Binary: bin, BinarySHA256: h, Env: map[string]string{"DYLD_INSERT_LIBRARIES": "/x.dylib"}},
		"GGML other":       {Binary: bin, BinarySHA256: h, Env: map[string]string{"GGML_METAL_PATH_RESOURCES": "/x"}},
		"one bad of many":  {Binary: bin, BinarySHA256: h, Env: map[string]string{"GGML_METAL_PQ2_COEF": "1", "LLAMA_API_KEY": "k"}},
		"url":              {URL: "http://127.0.0.1:8080", Env: map[string]string{"GGML_METAL_PQ2_COEF": "1"}},
	} {
		c.ID = "m"
		if c.URL == "" {
			c.Model = "/m.gguf"
		}
		if err := c.Check(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	c := Config{Env: all}
	if got := strings.Join(c.EnvPairs(), " "); got != "GGML_METAL_PQ2_COEF=1 GGML_METAL_SSM_CONV_ROWS=1 LLAMA_MTP_PREFILL_LEAN=1" {
		t.Fatalf("pairs %q", got)
	}
	if (Config{}).EnvPairs() != nil {
		t.Fatal("pairs without env")
	}
	// runtime: a label of a pinned binary
	if err := (Config{ID: "m", Model: "/m.gguf", BinarySHA256: h, Runtime: "PrismML-Eng/llama.cpp@prism-b12178-03ec600"}).Check(); err != nil {
		t.Fatal(err)
	}
	for _, c := range []Config{{Runtime: "x"}, {BinarySHA256: h, Runtime: "a b"}, {BinarySHA256: h, Runtime: strings.Repeat("a", 129)}} {
		c.ID, c.Model = "m", "/m.gguf"
		if c.Check() == nil {
			t.Errorf("runtime %q accepted", c.Runtime)
		}
	}
}

// The env pairs reach llama-server's environment after the filtered node environment.
func TestEnvInLaunch(t *testing.T) {
	c, bin, pf := pinFixture(t)
	c.MMProj = ""
	c.Binary, c.BinarySHA256, c.LibrarySHA256 = bin, digest("binary"), libsOf()
	c.Env = map[string]string{"GGML_METAL_PQ2_COEF": "1"}
	if err := os.Chmod(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GGML_METAL_SSM_CONV_ROWS", "1") // from the node's environment: never passed on
	s := New(c, quiet())
	s.PinFile = pf
	l, err := s.prepare(context.Background(), nil, s.prepGen.Add(1))
	if err != nil {
		t.Fatal(err)
	}
	defer l.clean()
	if !slices.Contains(l.env, "GGML_METAL_PQ2_COEF=1") || slices.Contains(l.env, "GGML_METAL_SSM_CONV_ROWS=1") {
		t.Fatalf("env %q", l.env)
	}
	st := s.Status()
	if st.SpecType != "none" || !slices.Equal(st.Env, []string{"GGML_METAL_PQ2_COEF=1"}) {
		t.Fatalf("status %+v", st)
	}
}

func draftFixture(t *testing.T) (Config, string, string) {
	c, bin, pf := pinFixture(t)
	c.Draft = writeFile(t, filepath.Join(filepath.Dir(c.Model), "mtp.gguf"), "drafter")
	c.Args = []string{"--spec-type", "draft-mtp"}
	return c, bin, pf
}

// A draft is pinned like the mmproj: on first use, from config.json, reset by PinNow, refused on a mismatch; it
// is watched (sandbox read set, mapped-file and running checks) and started as -md with its real path.
func TestDraftPins(t *testing.T) {
	c, bin, pf := draftFixture(t)
	p, watch, _, err := Verify(c, bin, pf, quiet())
	if err != nil || p.Draft != digest("drafter") {
		t.Fatalf("%+v %v", p, err)
	}
	if st, err := StoredPins(c, pf); err != nil || st.Draft != digest("drafter") {
		t.Fatalf("stored %+v %v", st, err)
	}
	if _, _, _, d := RealFiles(watch); d == "" || filepath.Base(d) != "mtp.gguf" {
		t.Fatalf("draft not in the watch list: %q", d)
	}
	files, _, _ := readSet(watch, bin, func(string) bool { return false })
	if !slices.ContainsFunc(files, func(f string) bool { return filepath.Base(f) == "mtp.gguf" }) {
		t.Fatalf("draft not in the sandbox read set: %q", files)
	}
	// changed after the first-use pin: refused until a reset
	writeFile(t, c.Draft, "other drafter")
	if _, _, _, err := Verify(c, bin, pf, quiet()); !isRefused(err) || !strings.Contains(err.Error(), "draft") {
		t.Fatalf("changed draft accepted: %v", err)
	}
	if err := Changed(watch); !isRefused(err) {
		t.Fatalf("running check missed the changed draft: %v", err)
	}
	p, err = PinNow(c, bin, pf)
	if err != nil || p.Draft != digest("other drafter") {
		t.Fatalf("reset %+v %v", p, err)
	}
	if _, _, _, err := Verify(c, bin, pf, quiet()); err != nil {
		t.Fatalf("after reset: %v", err)
	}
	// from config.json
	resetHashed()
	c.SHA256, c.MMProjSHA256, c.BinarySHA256, c.LibrarySHA256 = Hashes{digest("weights")}, digest("projector"), digest("binary"), libsOf()
	if c.PinSource(pf) != PinFirstUse {
		t.Fatal("config pins without draftSha256 count as complete")
	}
	c.DraftSHA256 = digest("other drafter")
	if c.PinSource(pf) != PinConfig {
		t.Fatal("pin source")
	}
	if _, _, _, err := Verify(c, bin, pf, quiet()); err != nil {
		t.Fatal(err)
	}
	c.DraftSHA256 = digest("drafter")
	if _, _, _, err := Verify(c, bin, pf, quiet()); !isRefused(err) || !strings.Contains(err.Error(), "draft") {
		t.Fatalf("draftSha256 mismatch accepted: %v", err)
	}
	if _, _, _, err := Verify(c, bin, "", quiet()); !isRefused(err) {
		t.Fatalf("draftSha256 mismatch accepted without a pin file: %v", err)
	}
	// the node starts the checked file as -md
	c.DraftSHA256 = digest("other drafter")
	c.Binary = bin
	if err := os.Chmod(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	s := New(c, quiet())
	s.PinFile = pf
	l, err := s.prepare(context.Background(), nil, s.prepGen.Add(1))
	if err != nil {
		t.Fatal(err)
	}
	defer l.clean()
	i := slices.Index(l.args, "-md")
	if i < 0 || filepath.Base(l.args[i+1]) != "mtp.gguf" || !filepath.IsAbs(l.args[i+1]) {
		t.Fatalf("args %q", l.args)
	}
	if st := s.Status(); st.SpecType != "draft-mtp" || st.Pins == nil || st.Pins.Draft != digest("other drafter") {
		t.Fatalf("status %+v", st)
	}
}

func TestEngineMemoryDefault(t *testing.T) {
	total := memTotalMB()
	base := defaultEngineMB(total, 1024)
	capped := func(mb int) int { // the derived cap stays within the machine's memory
		if total > 0 {
			return min(mb, total)
		}
		return mb
	}
	for _, x := range []struct {
		c    Config
		want int
	}{
		{Config{}, base},
		{Config{MemoryMB: 1000}, capped(max(base, 3048))},
		{Config{MemoryMB: 13000}, capped(max(base, 17530))},
		{Config{MemoryMB: 13000, MemoryMaxMB: 9000}, 9000}, // the explicit cap wins
		{Config{MemoryMaxMB: 2000}, 2000},
	} {
		if got := x.c.engineMemoryMB(1024); got != x.want {
			t.Errorf("%+v: %d, want %d", x.c, got, x.want)
		}
	}
	// the derived cap never exceeds the machine's memory; an explicit one is kept
	if got := (Config{MemoryMB: 13000}).defaultCapMB(8192, 512); got != 8192 {
		t.Errorf("13000 MB model on 8 GB: cap %d", got)
	}
	if got := (Config{MemoryMB: 13000}).defaultCapMB(65536, 512); got != 17530 {
		t.Errorf("13000 MB model on 64 GB: cap %d", got)
	}
	if got := (Config{MemoryMB: 13000}).defaultCapMB(0, 512); got != 17530 { // memory unknown
		t.Errorf("unknown memory: cap %d", got)
	}
	if got := (Config{}).defaultCapMB(8192, 512); got != defaultEngineMB(8192, 512) {
		t.Errorf("no memoryMB: cap %d", got)
	}
	// absurd values are refused when the config is loaded
	for _, c := range []Config{{MemoryMB: maxMemoryMB + 1}, {MemoryMaxMB: maxMemoryMB + 1}, {MemoryMB: -1}, {MemoryMB: 1 << 62}} {
		c.ID, c.Model = "m", "/m.gguf"
		if c.Check() == nil {
			t.Errorf("memoryMB %d memoryMaxMB %d accepted", c.MemoryMB, c.MemoryMaxMB)
		}
	}
	if err := (Config{ID: "m", Model: "/m.gguf", MemoryMB: maxMemoryMB, MemoryMaxMB: maxMemoryMB}).Check(); err != nil {
		t.Fatal(err)
	}
	// MemoryHigh (5/6 of the cap) stays above memoryMB and a full prompt cache
	for _, mb := range []int{500, 3500, 13000, 40000} {
		if cap := (Config{MemoryMB: mb}).defaultCapMB(0, 512); cap*5/6 < mb+promptCacheMB {
			t.Errorf("memoryMB %d: cap %d puts MemoryHigh below it", mb, cap)
		}
	}
}

// A llama.cpp-only directory is shown whole only outside home and node directories.
func TestWholeDirOK(t *testing.T) {
	d := tempDir(t)
	dir := filepath.Join(d, "build", "bin")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "llama-server"), "binary")
	writeFile(t, filepath.Join(dir, "llama-cli"), "cli")
	if !wholeDirOK(nil)(dir) {
		t.Fatal("dedicated directory refused")
	}
	if wholeDirOK([]string{d})(dir) {
		t.Fatal("directory under a protected one shown whole")
	}
	if wholeDirOK([]string{filepath.Join(dir, "x")})(dir) {
		t.Fatal("directory above a protected one shown whole")
	}
	for _, h := range []string{"/home/u/llama.cpp/build/bin", "/root/llama.cpp/build/bin", "/Users/u/llama.cpp/build/bin"} {
		if wholeDirOK(nil)(h) {
			t.Errorf("%s shown whole", h)
		}
	}
	// the fork built under the home directory: the binary as a file, its directory only listed
	ws := []Watch{{Role: "llama-server", Path: filepath.Join(dir, "llama-server")}}
	files, dirs, list := readSet(ws, filepath.Join(dir, "llama-server"), wholeDirOK([]string{d}))
	if len(dirs) != 0 || !slices.Equal(files, []string{filepath.Join(dir, "llama-server")}) || !slices.Equal(list, []string{dir}) {
		t.Fatalf("files %q dirs %q list %q", files, dirs, list)
	}
}
