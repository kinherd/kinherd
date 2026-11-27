// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// An adapter gets in only through lora: every llama-server adapter flag in args stays refused.
func TestLoraArgsRefused(t *testing.T) {
	for _, a := range [][]string{
		{"--lora", "/a.gguf"}, {"--lora=/a.gguf"}, {"--lora-scaled", "/a.gguf:1"}, {"--lora-scaled=/a.gguf:0.5"},
		{"--lora-init-without-apply"}, {"--control-vector", "/c.gguf"}, {"--control-vector-scaled", "/c.gguf:1"},
		{"--control-vector-layer-range", "1", "2"}, {"--lora-base", "/b.gguf"},
	} {
		c := Config{ID: "m", Model: "/m.gguf", Lora: "/a.gguf", Args: a}
		if err := c.Check(); err == nil {
			t.Errorf("%q accepted", a)
		}
	}
}

func TestLoraCheck(t *testing.T) {
	h := digest("a")
	for name, c := range map[string]Config{
		"loraSha256 alone":   {LoraSHA256: h},
		"loraScale alone":    {LoraScale: 0.5},
		"bad loraSha256":     {Lora: "/a.gguf", LoraSHA256: "abc"},
		"negative scale":     {Lora: "/a.gguf", LoraScale: -0.5},
		"scale above 2":      {Lora: "/a.gguf", LoraScale: 2.5},
		"tiny scale":         {Lora: "/a.gguf", LoraScale: 1e-50},
		"NaN scale":          {Lora: "/a.gguf", LoraScale: math.NaN()},
		"infinite scale":     {Lora: "/a.gguf", LoraScale: math.Inf(1)},
		"comma in path":      {Lora: "/a.gguf,/b.gguf"},
		"colon in path":      {Lora: "/x:2/a.gguf"},
		"trailing space":     {Lora: "/a.gguf "},
		"split adapter":      {Lora: "/a-00001-of-00002.gguf"},
		"url with lora":      {URL: "http://127.0.0.1:8080", Lora: "/a.gguf"},
		"url with loraScale": {URL: "http://127.0.0.1:8080", LoraScale: 1},
	} {
		c.ID = "m"
		if c.URL == "" {
			c.Model = "/m.gguf"
		}
		if err := c.Check(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for _, s := range []float64{0, 0.01, 0.75, 1, 2} {
		if err := (Config{ID: "m", Model: "/m.gguf", Lora: "/a.gguf", LoraSHA256: h, LoraScale: s}).Check(); err != nil {
			t.Errorf("scale %v: %v", s, err)
		}
	}
}

// The node renders the adapter as --lora-scaled FNAME:SCALE; launchSha256 covers the file name and the scale,
// not its directory.
func TestLoraLaunchArgv(t *testing.T) {
	c := Config{ID: "home-assistant-e2b", Model: "/models/gemma-4-E2B-it-Q4_0.gguf", Tools: true}
	plain := c.LaunchArgv()
	c.Lora, c.LoraScale = "/models/e2b-ha.gguf", 0.75
	a := c.args(0)
	if i := slices.Index(a, "--lora-scaled"); i < 0 || a[i+1] != "/models/e2b-ha.gguf:0.75" {
		t.Fatalf("args %q", a)
	}
	argv := c.LaunchArgv()
	if i := slices.Index(argv, "--lora-scaled"); i < 0 || argv[i+1] != "e2b-ha.gguf:0.75" {
		t.Fatalf("launch argv %q", argv)
	}
	if slices.Equal(argv, plain) {
		t.Fatal("the adapter does not change the launch")
	}
	c.Lora = "/elsewhere/e2b-ha.gguf"
	if !slices.Equal(c.LaunchArgv(), argv) {
		t.Fatal("the adapter's directory changed the launch")
	}
	c.LoraScale = 1
	one := c.LaunchArgv()
	c.LoraScale = 0 // the default is 1
	if !slices.Equal(c.LaunchArgv(), one) || slices.Equal(one, argv) {
		t.Fatalf("scale: %q vs %q", one, argv)
	}
	if i := slices.Index(one, "--lora-scaled"); one[i+1] != "e2b-ha.gguf:1" {
		t.Fatalf("default scale rendered as %q", one[i+1])
	}
}

// Requests cannot pick or change adapters: llama-server's per-request "lora" field is dropped.
func TestLoraNotARequestField(t *testing.T) {
	for _, f := range []string{"lora", "lora_adapters", "control_vectors"} {
		if allowedFields[f] {
			t.Errorf("request field %q reaches llama-server", f)
		}
	}
}

func loraFixture(t *testing.T) (Config, string, string) {
	c, bin, pf := pinFixture(t)
	c.Lora = writeFile(t, filepath.Join(filepath.Dir(c.Model), "ha.gguf"), "adapter")
	c.LoraScale = 0.75
	return c, bin, pf
}

// An adapter is pinned like the draft: on first use, from config.json, reset by PinNow, refused on a mismatch; it
// is watched (sandbox read set, running checks) and started with its real path.
func TestLoraPins(t *testing.T) {
	c, bin, pf := loraFixture(t)
	p, watch, _, err := Verify(c, bin, pf, quiet())
	if err != nil || p.Lora != digest("adapter") {
		t.Fatalf("%+v %v", p, err)
	}
	if st, err := StoredPins(c, pf); err != nil || st.Lora != digest("adapter") {
		t.Fatalf("stored %+v %v", st, err)
	}
	if l := RealLora(watch); l == "" || filepath.Base(l) != "ha.gguf" {
		t.Fatalf("lora not in the watch list: %q", l)
	}
	files, _, _ := readSet(watch, bin, func(string) bool { return false })
	if !slices.ContainsFunc(files, func(f string) bool { return filepath.Base(f) == "ha.gguf" }) {
		t.Fatalf("lora not in the sandbox read set: %q", files)
	}
	writeFile(t, c.Lora, "other adapter")
	if _, _, _, err := Verify(c, bin, pf, quiet()); !isRefused(err) || !strings.Contains(err.Error(), "lora") {
		t.Fatalf("changed lora accepted: %v", err)
	}
	if err := Changed(watch); !isRefused(err) {
		t.Fatalf("running check missed the changed lora: %v", err)
	}
	if p, err = PinNow(c, bin, pf); err != nil || p.Lora != digest("other adapter") {
		t.Fatalf("reset %+v %v", p, err)
	}
	resetHashed()
	c.SHA256, c.MMProjSHA256, c.BinarySHA256, c.LibrarySHA256 = Hashes{digest("weights")}, digest("projector"), digest("binary"), libsOf()
	if c.PinSource(pf) != PinFirstUse {
		t.Fatal("config pins without loraSha256 count as complete")
	}
	c.LoraSHA256 = digest("adapter")
	if _, _, _, err := Verify(c, bin, pf, quiet()); !isRefused(err) || !strings.Contains(err.Error(), "lora") {
		t.Fatalf("loraSha256 mismatch accepted: %v", err)
	}
	if _, _, _, err := Verify(c, bin, "", quiet()); !isRefused(err) {
		t.Fatalf("loraSha256 mismatch accepted without a pin file: %v", err)
	}
	c.LoraSHA256 = digest("other adapter")
	if c.PinSource(pf) != PinConfig {
		t.Fatal("pin source")
	}
	// the node starts the checked file as --lora-scaled <real path>:<scale>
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
	i := slices.Index(l.args, "--lora-scaled")
	if i < 0 || !strings.HasSuffix(l.args[i+1], "/ha.gguf:0.75") || !filepath.IsAbs(l.args[i+1]) {
		t.Fatalf("args %q", l.args)
	}
	if st := s.Status(); st.Pins == nil || st.Pins.Lora != digest("other adapter") {
		t.Fatalf("status %+v", st)
	}
}

// A symlink whose target llama-server would split (',' or ':') is refused: the node starts the resolved path.
func TestLoraRealPathRefused(t *testing.T) {
	c, bin, pf := loraFixture(t)
	bad := filepath.Join(filepath.Dir(c.Model), "x,y")
	if err := os.Mkdir(bad, 0o700); err != nil {
		t.Fatal(err)
	}
	target := writeFile(t, filepath.Join(bad, "ha.gguf"), "adapter")
	link := filepath.Join(filepath.Dir(c.Model), "link.gguf")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	c.Lora = link
	if err := c.Check(); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := Verify(c, bin, pf, quiet()); !isRefused(err) || !strings.Contains(err.Error(), "','") {
		t.Fatalf("resolved path with a comma accepted: %v", err)
	}
}
