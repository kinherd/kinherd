// SPDX-License-Identifier: Apache-2.0

package recipe

import (
	"io/fs"
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/signing"
	"kinherd.dev/hub/server/seed"
)

// seedRing holds every embedded seed key (the hub seeds a recipe signed by any of them).
func seedRing(t *testing.T) *signing.Keyring {
	t.Helper()
	kr := signing.NewKeyring()
	for _, b := range seed.SeedKeys() {
		k, err := signing.ParsePublic(b)
		if err != nil {
			t.Fatal(err)
		}
		kr.Add(k)
	}
	return kr
}

func seedRecipes(t *testing.T) []*Recipe {
	t.Helper()
	files, _ := fs.Glob(seed.Recipes, "recipes/*.yaml")
	if len(files) < 2 {
		t.Fatalf("seed recipes: %v", files)
	}
	var out []*Recipe
	for _, f := range files {
		b, _ := fs.ReadFile(seed.Recipes, f)
		r, err := Parse(b)
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if _, err := seedRing(t).Verify(r.Doc); err != nil {
			t.Fatalf("%s: seed signature: %v (run scripts/sign-seeds.sh)", f, err)
		}
		out = append(out, r)
	}
	return out
}

var tv = Device{Manufacturer: "TCL", Model: "Smart TV Pro", SoC: "mt5879", OS: "Android 14 (API 34)", ABI: []string{"armeabi-v7a"}, RAMMB: 2458}
var pixel = Device{Manufacturer: "Google", Model: "Pixel 7 Pro", SoC: "Google GS201", OS: "Android 16 (API 36)", ABI: []string{"arm64-v8a", "armeabi-v7a"}, RAMMB: 11683}

func TestSeedRecipesMatch(t *testing.T) {
	all := seedRecipes(t)
	if r := Rank(all, tv); len(r) != 1 || r[0].Recipe.ID != "tcl-smart-tv-pro-mt9689" || r[0].Recipe.Node.Flavor != "nnapi" {
		t.Fatalf("tv: %+v", r)
	}
	tvr := Rank(all, tv)[0].Recipe
	if tvr.Models[0].NNAPIAccelerator != "mtk-mdla_shim" || tvr.Models[0].Tweaks["mmapModel"] != true || tvr.Node.Config["memoryBudgetMB"] == nil ||
		tvr.Verify.Benchmark.Expect["p50InvokeMs"] != "<40" || len(tvr.KnownIssues) != 4 {
		t.Fatalf("tv recipe fields: %+v", tvr)
	}
	if r := Rank(all, pixel); len(r) != 1 || r[0].Recipe.ID != "google-pixel-7-pro" || r[0].Recipe.Node.Flavor != "litert2" {
		t.Fatalf("pixel: %+v", r)
	}
	// Android 13 does not satisfy ">=14"; a 64-bit-only userspace does not satisfy armeabi-v7a.
	old := tv
	old.OS = "Android 13 (API 33)"
	if r := Rank(all, old); len(r) != 0 {
		t.Fatalf("android 13 matched: %+v", r)
	}
	a64 := tv
	a64.ABI = []string{"arm64-v8a"}
	if r := Rank(all, a64); len(r) != 0 {
		t.Fatal("abi mismatch matched")
	}
}

func mk(t *testing.T, y string) *Recipe {
	t.Helper()
	r, err := Parse([]byte(y))
	if err != nil {
		t.Fatalf("%v\n%s", err, y)
	}
	return r
}

const base = "schema: 1\ntitle: t\nnode: {adapter: android}\n"

func TestSpecificityAndVersions(t *testing.T) {
	generic := mk(t, base+"id: any-tcl\nversion: 1\nmatch: {manufacturer: tcl}\n")
	soc := mk(t, base+"id: mt-soc\nversion: 1\nmatch: {soc: [MT58]}\n")
	exact := mk(t, base+"id: exact\nversion: 1\nmatch: {manufacturer: TCL, model: 'Smart TV*', soc: [mt5879]}\n")
	exactV2 := mk(t, base+"id: exact\nversion: 2\nmatch: {manufacturer: TCL, model: 'Smart TV*', soc: [mt5879], os: {android: '>=15'}}\n")
	ram := mk(t, base+"id: big-ram\nversion: 1\nmatch: {minRamMB: 4096}\n")
	linux := mk(t, "schema: 1\ntitle: t\nnode: {adapter: linux}\nid: pi\nversion: 1\nmatch: {os: {linux: '>=6'}}\n")
	all := []*Recipe{generic, soc, exactV2, exact, ram, linux}
	got := Rank(all, tv)
	var ids []string
	for _, x := range got {
		ids = append(ids, x.Recipe.ID)
	}
	// exact v2 needs Android 15 and is the latest version of "exact", so "exact" drops out for this Android 14 TV.
	if strings.Join(ids, ",") != "mt-soc,any-tcl" {
		t.Fatalf("ranking: %v", ids)
	}
	tv15 := tv
	tv15.OS, tv15.OSVersion = "Android 15", "15"
	got = Rank(all, tv15)
	if got[0].Recipe.ID != "exact" || got[0].Recipe.Version != 2 || got[0].Score <= got[1].Score {
		t.Fatalf("most specific first: %+v", got)
	}
	if r := Rank(all, Device{Manufacturer: "Raspberry Pi", Model: "5", OS: "Linux 6.6.31", RAMMB: 8192}); len(r) != 1 || r[0].Recipe.ID != "pi" { // big-ram is for android
		t.Fatalf("linux: %+v", r)
	}
}

// match.minDiskReadMBps: a device that reads its model volume slower, or does not report the speed, does not match.
func TestMinDiskReadMBps(t *testing.T) {
	mac := "schema: 1\ntitle: t\nnode: {adapter: mac}\n"
	fast := mk(t, mac+"id: big-mmap\nversion: 1\nmatch: {minRamMB: 24000, minDiskReadMBps: 1500}\n")
	plain := mk(t, mac+"id: big\nversion: 1\nmatch: {minRamMB: 24000}\n")
	onlyDisk := mk(t, mac+"id: disk\nversion: 1\nmatch: {minDiskReadMBps: 100}\n")
	if onlyDisk.Match.MinDiskReadMBps != 100 {
		t.Fatalf("%+v", onlyDisk.Match)
	}
	d := Device{Manufacturer: "Apple", Model: "Mac arm64", OS: "macOS", OSVersion: "26.1", RAMMB: 36864}
	for _, x := range []struct {
		mbps  int
		first string
		n     int
	}{{0, "big", 1}, {800, "big", 2}, {1500, "big-mmap", 3}, {5000, "big-mmap", 3}} {
		d.DiskReadMBps = x.mbps
		r := Rank([]*Recipe{fast, plain, onlyDisk}, d)
		if len(r) != x.n || r[0].Recipe.ID != x.first {
			t.Errorf("%d MB/s: %+v", x.mbps, r)
		}
	}
	d.DiskReadMBps = 1500
	if fast.Score(d) != plain.Score(d)+1 {
		t.Fatalf("score %d vs %d", fast.Score(d), plain.Score(d))
	}
}

func TestConstraints(t *testing.T) {
	cases := []struct {
		c, v string
		ok   bool
	}{
		{">=14", "14", true}, {">=14", "14.1", true}, {">=14", "13", false}, {">=14", "Android 16 (API 36)", true},
		{"<16", "15.9", true}, {"<16", "16", false}, {">=14,<16", "15", true}, {">=14,<16", "16.0", false},
		{"14", "14.0.1", true}, {"=14", "15", false}, {"<=14", "14.2", true}, {">14", "14.2", false}, {">14", "15", true},
		{"!=13", "13.1", false}, {"^6", "6.9", true}, {"^6", "7", false}, {"~6.1", "6.1.9", true}, {"~6.1", "6.2", false},
		{">=14", "", false}, {"v1", "1", true},
	}
	for _, c := range cases {
		k, err := ParseConstraint(c.c)
		if err != nil {
			t.Fatalf("%s: %v", c.c, err)
		}
		if got := k.Allows(c.v); got != c.ok {
			t.Errorf("%q allows %q = %v, want %v", c.c, c.v, got, c.ok)
		}
	}
	for _, bad := range []string{"", ">=", ">=x", "1.2.3.4.5", ">=14,"} {
		if _, err := ParseConstraint(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestValidation(t *testing.T) {
	bad := map[string]string{
		"schema":       "schema: 2\nid: x\nversion: 1\ntitle: t\nnode: {adapter: android}\nmatch: {model: m}\n",
		"match typo":   base + "id: x\nversion: 1\nmatch: {manufactuer: tcl}\n",
		"empty match":  base + "id: x\nversion: 1\nmatch: {}\n",
		"adapter":      "schema: 1\ntitle: t\nnode: {adapter: windows}\nid: x\nversion: 1\nmatch: {model: m}\n",
		"flavor":       "schema: 1\ntitle: t\nnode: {adapter: android, flavor: cuda}\nid: x\nversion: 1\nmatch: {model: m}\n",
		"version":      base + "id: x\nversion: 0\nmatch: {model: m}\n",
		"id":           base + "id: X Y\nversion: 1\nmatch: {model: m}\n",
		"os":           base + "id: x\nversion: 1\nmatch: {os: {android: 'latest'}}\n",
		"accel":        base + "id: x\nversion: 1\nmatch: {model: m}\nmodels: [{id: a, version: '1', accelerators: [tpu]}]\n",
		"tweak":        base + "id: x\nversion: 1\nmatch: {model: m}\nmodels: [{id: a, version: '1', tweaks: {numThreads: 0}}]\n",
		"verify model": base + "id: x\nversion: 1\nmatch: {model: m}\nmodels: [{id: a, version: '1'}]\nverify: {benchmark: {model: b, expect: {p50ms: '<1'}}}\n",
		"expect":       base + "id: x\nversion: 1\nmatch: {model: m}\nmodels: [{id: a, version: '1'}]\nverify: {benchmark: {model: a, expect: {p50ms: 'fast'}}}\n",
		"two docs":     base + "id: x\nversion: 1\nmatch: {model: m}\n---\nid: y\n",
		"disk speed":   base + "id: x\nversion: 1\nmatch: {minDiskReadMBps: -1}\n",
		"disk typo":    base + "id: x\nversion: 1\nmatch: {minDiskReadMBs: 100}\n",
	}
	for name, y := range bad {
		if _, err := Parse([]byte(y)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// JSON input parses to the same document as YAML.
	j := mk(t, `{"schema":1,"id":"x","version":1,"title":"t","node":{"adapter":"android"},"match":{"model":"m","soc":"single"},"models":[{"id":"a","version":1}]}`)
	if j.Match.SoC[0] != "single" || j.Models[0].Version != "1" {
		t.Fatalf("json: %+v", j)
	}
}

func TestSignDocumentYAML(t *testing.T) {
	pub, priv, _ := signing.GenerateKey()
	kr := signing.NewKeyring(pub)
	src := "# keep me\n" + base + "id: x\nversion: 1\nmatch:\n  model: m   # inline comment\n  soc: [a, b]\n"
	out, sig, err := SignDocument([]byte(src), priv)
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if !strings.Contains(s, "# keep me") || !strings.Contains(s, "# inline comment") || !strings.Contains(s, "keyId: "+sig.KeyID) {
		t.Fatalf("layout lost:\n%s", s)
	}
	if kid, err := VerifyDocument(out, kr); err != nil || kid != signing.KeyID(pub) {
		t.Fatalf("verify: %v", err)
	}
	// Re-signing replaces the signature instead of adding a second one.
	out2, _, err := SignDocument(out, priv)
	if err != nil || strings.Count(string(out2), "signature:") != 1 {
		t.Fatalf("re-sign: %v\n%s", err, out2)
	}
	// Comments are not signed; content is.
	if _, err := VerifyDocument([]byte(strings.Replace(s, "# keep me", "# changed", 1)), kr); err != nil {
		t.Fatalf("comment change broke the signature: %v", err)
	}
	if _, err := VerifyDocument([]byte(strings.Replace(s, "model: m", "model: n", 1)), kr); err == nil {
		t.Fatal("tampered YAML verified")
	}
	// The same recipe as JSON verifies with the YAML signature (one canonical form).
	doc, _ := DecodeDoc(out)
	c, _ := signing.Canonical(doc)
	if _, err := VerifyDocument(c, kr); err != nil {
		t.Fatalf("canonical JSON of a signed YAML: %v", err)
	}
	// JSON files are signed too.
	jout, _, err := SignDocument([]byte(`{"schema":1,"id":"m","sha256":"<40"}`), priv)
	if err != nil || !strings.Contains(string(jout), `"<40"`) {
		t.Fatalf("json sign: %v %s", err, jout)
	}
	if _, err := VerifyDocument(jout, kr); err != nil {
		t.Fatal(err)
	}
}
