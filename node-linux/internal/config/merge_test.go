// SPDX-License-Identifier: Apache-2.0

package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/node-linux/internal/llm"
)

func testPaths(t *testing.T) Paths {
	h := t.TempDir()
	return Paths{Config: filepath.Join(h, "config"), Data: filepath.Join(h, "data"), State: filepath.Join(h, "state")}
}

func TestAddLLMKeepsUserConfigAndBacksUp(t *testing.T) {
	p := testPaths(t)
	orig := `{"name":"box","policy":{"requireAC":true,"requireIdle":true,"idleMinutes":30,"maxOtherCPUPercent":10,"checkSeconds":2},
 "futureKey":{"x":1},"llm":[{"id":"old","model":"/m/old.gguf","someNewField":true}]}`
	if err := WriteSecret(filepath.Join(p.Config, "config.json"), []byte(orig)); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	added, backup, err := AddLLM(p, []llm.Config{{ID: "new", Model: "/m/new.gguf"}, {ID: "dup", Model: "/m/old.gguf"}, {ID: "old", Model: "/m/x.gguf"}}, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(added) != 1 || added[0].ID != "new" {
		t.Fatalf("added %+v, want only new (same file or id is skipped)", added)
	}
	if b, err := os.ReadFile(backup); err != nil || string(b) != orig {
		t.Fatalf("backup %s: %q %v", backup, b, err)
	}
	if !strings.HasSuffix(backup, "config.json.bak-20261120T100000Z") {
		t.Fatalf("backup name %s", backup)
	}
	if st, _ := os.Stat(backup); st.Mode().Perm() != 0o600 {
		t.Fatalf("backup mode %v", st.Mode())
	}
	b, _ := os.ReadFile(filepath.Join(p.Config, "config.json"))
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	var pol, want map[string]any
	_ = json.Unmarshal(doc["policy"], &pol)
	_ = json.Unmarshal([]byte(`{"requireAC":true,"requireIdle":true,"idleMinutes":30,"maxOtherCPUPercent":10,"checkSeconds":2}`), &want)
	if len(pol) != len(want) || pol["idleMinutes"] != want["idleMinutes"] || pol["maxOtherCPUPercent"] != want["maxOtherCPUPercent"] {
		t.Fatalf("policy changed: %s", doc["policy"])
	}
	if !strings.Contains(string(b), `"futureKey": {`) || !strings.Contains(string(b), `"someNewField": true`) {
		t.Fatalf("unknown keys lost:\n%s", b)
	}
	if _, ok := doc["memoryLimitMB"]; ok {
		t.Fatal("defaults were written into the file")
	}
	s, err := LoadSettings(p)
	if err != nil || len(s.LLM) != 2 || s.Policy.IdleMinutes != 30 {
		t.Fatalf("settings %+v %v", s, err)
	}

	// again: nothing to do, no new backup, file untouched
	added, backup, err = AddLLM(p, []llm.Config{{ID: "new", Model: "/m/new.gguf"}}, now.Add(time.Hour))
	if err != nil || len(added) != 0 || backup != "" {
		t.Fatalf("second run: %v %q %v", added, backup, err)
	}
	if b2, _ := os.ReadFile(filepath.Join(p.Config, "config.json")); string(b2) != string(b) {
		t.Fatal("second run rewrote config.json")
	}
	if m, _ := filepath.Glob(filepath.Join(p.Config, "config.json.bak-*")); len(m) != 1 {
		t.Fatalf("backups %v", m)
	}
}

func TestAddLLMFreshFileKeepsGuestDefaults(t *testing.T) {
	p := testPaths(t)
	added, backup, err := AddLLM(p, []llm.Config{{ID: "m", Model: "/m/m.gguf"}}, time.Now())
	if err != nil || len(added) != 1 || backup != "" {
		t.Fatalf("%v %q %v", added, backup, err)
	}
	b, _ := os.ReadFile(filepath.Join(p.Config, "config.json"))
	var doc map[string]json.RawMessage
	_ = json.Unmarshal(b, &doc)
	if len(doc) != 1 {
		t.Fatalf("a fresh config.json should only hold llm: %s", b)
	}
	s, _ := LoadSettings(p)
	if s.Policy != Defaults().Policy {
		t.Fatalf("policy %+v, want the defaults", s.Policy)
	}
}

func TestAddLLMRefusesBrokenOrInvalid(t *testing.T) {
	p := testPaths(t)
	path := filepath.Join(p.Config, "config.json")
	_ = WriteSecret(path, []byte(`{"policy": `))
	if _, _, err := AddLLM(p, []llm.Config{{ID: "m", Model: "/m.gguf"}}, time.Now()); err == nil {
		t.Fatal("broken config.json was rewritten")
	}
	if b, _ := os.ReadFile(path); string(b) != `{"policy": ` {
		t.Fatal("broken file changed")
	}
	_ = WriteSecret(path, []byte(`{}`))
	if _, _, err := AddLLM(p, []llm.Config{{ID: "Bad ID", Model: "/m.gguf"}}, time.Now()); err == nil {
		t.Fatal("invalid entry accepted")
	}
	if m, _ := filepath.Glob(path + ".bak-*"); len(m) != 0 {
		t.Fatalf("backup without a change: %v", m)
	}
}

func TestAddLLMSameFileBySymlink(t *testing.T) {
	p := testPaths(t)
	dir := t.TempDir()
	real := filepath.Join(dir, "a.gguf")
	_ = os.WriteFile(real, []byte("x"), 0o600)
	link := filepath.Join(dir, "b.gguf")
	if err := os.Symlink(real, link); err != nil {
		t.Skip(err)
	}
	if _, _, err := AddLLM(p, []llm.Config{{ID: "a", Model: real}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	added, _, err := AddLLM(p, []llm.Config{{ID: "b", Model: link}}, time.Now())
	if err != nil || len(added) != 0 {
		t.Fatalf("the same file through a symlink was added again: %v %v", added, err)
	}
}

func TestAddLLMWritesThroughSymlink(t *testing.T) {
	p := testPaths(t)
	dots := t.TempDir()
	real := filepath.Join(dots, "aigw-config.json")
	if err := os.WriteFile(real, []byte(`{"name":"box"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.MkdirAll(p.Config, 0o700)
	link := filepath.Join(p.Config, "config.json")
	if err := os.Symlink(real, link); err != nil {
		t.Skip(err)
	}
	st0, _ := os.Stat(dots)
	if _, _, err := AddLLM(p, []llm.Config{{ID: "m", Model: "/m/m.gguf"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("config.json is no longer a symlink: %v %v", fi.Mode(), err)
	}
	b, _ := os.ReadFile(real)
	if !strings.Contains(string(b), `"m"`) || !strings.Contains(string(b), `"box"`) {
		t.Fatalf("target not updated: %s", b)
	}
	if st, _ := os.Stat(dots); st.Mode().Perm() != st0.Mode().Perm() {
		t.Fatalf("target directory mode changed %v -> %v", st0.Mode().Perm(), st.Mode().Perm())
	}
	if s, err := LoadSettings(p); err != nil || len(s.LLM) != 1 {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestAddLLMBackupsWithinOneSecondDoNotOverwrite(t *testing.T) {
	p := testPaths(t)
	path := filepath.Join(p.Config, "config.json")
	orig := `{"name":"box"}`
	_ = WriteSecret(path, []byte(orig))
	now := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	_, b1, err := AddLLM(p, []llm.Config{{ID: "a", Model: "/m/a.gguf"}}, now)
	if err != nil {
		t.Fatal(err)
	}
	_, b2, err := AddLLM(p, []llm.Config{{ID: "b", Model: "/m/b.gguf"}}, now.Add(300*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	if b1 == b2 {
		t.Fatalf("same backup name %s", b1)
	}
	if b, _ := os.ReadFile(b1); string(b) != orig {
		t.Fatalf("first backup lost the original: %s", b)
	}
	if b, _ := os.ReadFile(b2); !strings.Contains(string(b), `"a"`) || strings.Contains(string(b), `"b"`) {
		t.Fatalf("second backup: %s", b)
	}
	if st, _ := os.Stat(b2); st.Mode().Perm() != 0o600 {
		t.Fatalf("backup mode %v", st.Mode())
	}
}

func TestAddLLMKeepsCaseVariantKey(t *testing.T) {
	p := testPaths(t)
	path := filepath.Join(p.Config, "config.json")
	_ = WriteSecret(path, []byte(`{"LLM":[{"id":"old","model":"/m/old.gguf"}]}`))
	if s, _ := LoadSettings(p); len(s.LLM) != 1 {
		t.Fatalf("precondition: LoadSettings reads \"LLM\": %+v", s.LLM)
	}
	added, _, err := AddLLM(p, []llm.Config{{ID: "new", Model: "/m/new.gguf"}, {ID: "x", Model: "/m/old.gguf"}}, time.Now())
	if err != nil || len(added) != 1 {
		t.Fatalf("%v %v", added, err)
	}
	b, _ := os.ReadFile(path)
	var doc map[string]json.RawMessage
	_ = json.Unmarshal(b, &doc)
	if _, ok := doc["llm"]; ok || len(doc) != 1 {
		t.Fatalf("a second llm key was added: %s", b)
	}
	s, _ := LoadSettings(p)
	if len(s.LLM) != 2 {
		t.Fatalf("models %+v, want old and new", s.LLM)
	}

	_ = WriteSecret(path, []byte(`{"LLM":[],"llm":[]}`))
	if _, _, err := AddLLM(p, []llm.Config{{ID: "new", Model: "/m/new.gguf"}}, time.Now()); err == nil {
		t.Fatal("two case variants of llm accepted")
	}
}

// SetLLMPins writes the digests into one llm entry and keeps everything else.
func TestSetLLMPins(t *testing.T) {
	p := testPaths(t)
	orig := `{"name":"box","llm":[{"id":"a","model":"/m/a.gguf","mmproj":"/m/p.gguf","draft":"/m/d.gguf","lora":"/m/l.gguf","loraScale":0.75,"args":["--spec-type","draft-mtp"],"someNewField":true},{"id":"b","model":"/m/b.gguf"}]}`
	if err := WriteSecret(filepath.Join(p.Config, "config.json"), []byte(orig)); err != nil {
		t.Fatal(err)
	}
	h := strings.Repeat("a", 64)
	backup, err := SetLLMPins(p, "a", llm.Pins{Model: []string{h}, MMProj: h, Draft: h, Lora: h, Binary: h, Libraries: map[string]string{"libllama.so": h}}, time.Now())
	if err != nil || backup == "" {
		t.Fatal(backup, err)
	}
	b, _ := os.ReadFile(filepath.Join(p.Config, "config.json"))
	s, err := LoadSettings(p)
	if err != nil || len(s.LLM) != 2 || s.LLM[0].BinarySHA256 != h || s.LLM[0].MMProjSHA256 != h || s.LLM[0].DraftSHA256 != h || s.LLM[1].DraftSHA256 != "" || s.LLM[0].LoraSHA256 != h || s.LLM[0].LoraScale != 0.75 || s.LLM[1].LoraSHA256 != "" || s.LLM[0].LibrarySHA256["libllama.so"] != h ||
		len(s.LLM[0].SHA256) != 1 || s.LLM[1].BinarySHA256 != "" || !strings.Contains(string(b), "someNewField") || !strings.Contains(string(b), `"name": "box"`) {
		t.Fatalf("%s %v", b, err)
	}
	if _, err := SetLLMPins(p, "nope", llm.Pins{}, time.Now()); err == nil {
		t.Fatal("unknown id")
	}
}

// SetLLMPins keeps one spelling of each digest key (encoding/json matches keys case-insensitively).
func TestSetLLMPinsSpelling(t *testing.T) {
	p := testPaths(t)
	h := strings.Repeat("b", 64)
	orig := `{"llm":[{"id":"a","model":"/m/a.gguf","SHA256":"` + strings.Repeat("c", 64) + `","BinarySha256":"` + strings.Repeat("c", 64) + `"}]}`
	if err := WriteSecret(filepath.Join(p.Config, "config.json"), []byte(orig)); err != nil {
		t.Fatal(err)
	}
	if _, err := SetLLMPins(p, "a", llm.Pins{Model: []string{h}, Binary: h}, time.Now()); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(p.Config, "config.json"))
	s, err := LoadSettings(p)
	if err != nil || strings.Contains(string(b), "SHA256") || strings.Contains(string(b), "BinarySha256") || s.LLM[0].BinarySHA256 != h || s.LLM[0].SHA256[0] != h {
		t.Fatalf("%s %v", b, err)
	}
}
