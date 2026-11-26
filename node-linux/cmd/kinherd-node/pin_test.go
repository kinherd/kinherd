// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/llm"
)

// pin shows the pins; pin --reset pins the files as they are now and writes the digests into config.json.
func TestPinReset(t *testing.T) {
	h := t.TempDir()
	p := config.Paths{Config: filepath.Join(h, "config"), Data: filepath.Join(h, "data"), State: filepath.Join(h, "state")}
	model, bin := filepath.Join(h, "m.gguf"), filepath.Join(h, "llama-server")
	_ = os.WriteFile(model, []byte("weights"), 0o600)
	_ = os.WriteFile(bin, []byte("binary"), 0o700)
	sum := func(s string) string { d := sha256.Sum256([]byte(s)); return hex.EncodeToString(d[:]) }
	c := llm.Config{ID: "m", Model: model, Binary: bin, SHA256: llm.Hashes{sum("weights")}, BinarySHA256: sum("binary")}
	if _, _, err := config.AddLLM(p, []llm.Config{c}, time.Now()); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := pinModels(&out, p, []llm.Config{c}, "", false, time.Now()); err != nil || !strings.Contains(out.String(), "m (config)") ||
		!strings.Contains(out.String(), sum("binary")) {
		t.Fatalf("%s %v", out.String(), err)
	}
	_ = os.WriteFile(bin, []byte("upgraded"), 0o700)
	out.Reset()
	if err := pinModels(&out, p, []llm.Config{c}, "m", true, time.Now()); err != nil ||
		!strings.Contains(out.String(), sum("binary")+" → "+sum("upgraded")) || !strings.Contains(out.String(), "(unchanged)") {
		t.Fatalf("%s %v", out.String(), err)
	}
	s, _ := config.LoadSettings(p)
	if s.LLM[0].BinarySHA256 != sum("upgraded") {
		t.Fatalf("config.json not updated: %+v", s.LLM[0])
	}
	if _, _, _, err := llm.Verify(s.LLM[0], bin, filepath.Join(p.State, llm.PinFileName), nil); err != nil {
		t.Fatal(err)
	}
	if err := pinModels(&out, p, []llm.Config{c}, "other", true, time.Now()); err == nil {
		t.Fatal("unknown id")
	}
}

// pin --reset covers the draft: the old and new digest are shown and draftSha256 goes into config.json.
func TestPinResetDraft(t *testing.T) {
	h := t.TempDir()
	p := config.Paths{Config: filepath.Join(h, "config"), Data: filepath.Join(h, "data"), State: filepath.Join(h, "state")}
	model, draft, bin := filepath.Join(h, "m.gguf"), filepath.Join(h, "mtp.gguf"), filepath.Join(h, "llama-server")
	_ = os.WriteFile(model, []byte("weights"), 0o600)
	_ = os.WriteFile(draft, []byte("drafter"), 0o600)
	_ = os.WriteFile(bin, []byte("binary"), 0o700)
	sum := func(s string) string { d := sha256.Sum256([]byte(s)); return hex.EncodeToString(d[:]) }
	c := llm.Config{ID: "m", Model: model, Binary: bin, Draft: draft, Args: []string{"--spec-type", "draft-mtp"},
		SHA256: llm.Hashes{sum("weights")}, BinarySHA256: sum("binary"), DraftSHA256: sum("drafter")}
	if _, _, err := config.AddLLM(p, []llm.Config{c}, time.Now()); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(draft, []byte("new drafter"), 0o600)
	if _, _, _, err := llm.Verify(c, bin, filepath.Join(p.State, llm.PinFileName), nil); err == nil {
		t.Fatal("changed draft accepted")
	}
	var out bytes.Buffer
	if err := pinModels(&out, p, []llm.Config{c}, "m", true, time.Now()); err != nil ||
		!strings.Contains(out.String(), sum("drafter")+" → "+sum("new drafter")) {
		t.Fatalf("%s %v", out.String(), err)
	}
	s, _ := config.LoadSettings(p)
	if s.LLM[0].DraftSHA256 != sum("new drafter") {
		t.Fatalf("config.json not updated: %+v", s.LLM[0])
	}
	if _, _, _, err := llm.Verify(s.LLM[0], bin, filepath.Join(p.State, llm.PinFileName), nil); err != nil {
		t.Fatal(err)
	}
}

func TestFlagsFirst(t *testing.T) {
	if got := strings.Join(flagsFirst([]string{"m", "--reset"}), " "); got != "--reset m" {
		t.Fatal(got)
	}
	if got := strings.Join(flagsFirst([]string{"--reset", "--", "-odd"}), " "); got != "--reset -odd" {
		t.Fatal(got)
	}
}
