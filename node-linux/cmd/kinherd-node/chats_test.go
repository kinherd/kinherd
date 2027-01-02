// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/guest"
	"kinherd.dev/hub/node-linux/internal/llm"
	"kinherd.dev/hub/node-linux/internal/node"
	"kinherd.dev/hub/node-linux/internal/trust"
)

// writeChatPackage installs a chat package signed by priv (nil: not signed) and returns its model's digest.
func writeChatPackage(t *testing.T, p config.Paths, id string, kid string, priv ed25519.PrivateKey) string {
	t.Helper()
	sum := sha256.Sum256([]byte("GGUF " + id))
	digest := hex.EncodeToString(sum[:])
	doc := map[string]any{"schema": 1, "id": id, "version": "1.2", "task": "chat", "file": "m.gguf", "sha256": digest, "runtime": "llama.cpp",
		"accelerators": []any{"cpu"}, "memoryMB": 100}
	if priv != nil {
		b, err := trust.SignedBytes(doc)
		if err != nil {
			t.Fatal(err)
		}
		doc["signature"] = map[string]any{"keyId": kid, "sig": base64.StdEncoding.EncodeToString(ed25519.Sign(priv, b))}
	}
	dir := filepath.Join(p.Models(), id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	mf, _ := json.Marshal(doc)
	for name, b := range map[string][]byte{"manifest.json": mf, "m.gguf": []byte("GGUF " + id)} {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return digest
}

// status names a chat package, its signer and why others may not use its model, in the node's own words. A model of
// config.json has no such lines.
func TestStatusOfChatPackages(t *testing.T) {
	priv := ed25519.NewKeyFromSeed(make([]byte, 32))
	pub := priv.Public().(ed25519.PublicKey)
	sum := sha256.Sum256(pub)
	kid := hex.EncodeToString(sum[:8])
	p := pairedHome(t)
	c, err := config.LoadCredentials(p)
	if err != nil {
		t.Fatal(err)
	}
	c.Publishers = []trust.Key{{KeyID: kid, PublicKey: base64.StdEncoding.EncodeToString(pub), Name: "production"}}
	if err := config.SaveCredentials(p, c); err != nil {
		t.Fatal(err)
	}
	pins := &llm.Pins{Model: []string{writeChatPackage(t, p, "chat", kid, priv)}}
	writeChatPackage(t, p, "plain", "", nil)

	signed := "    package: chat v1.2, signed by publisher key " + kid + " (production)\n    others may use it: "
	on, off := guest.Decision{Serving: true}, guest.Decision{Reason: "user active"}
	loaded := llm.Status{ID: "chat", State: llm.StateLoaded, Pins: pins}
	gap, other := loaded, loaded
	gap.OwnerOnly = "llama-server runs without a sandbox"
	gap.Sandbox = &llm.SandboxStatus{Kind: llm.KindNone}
	idle := llm.Status{ID: "chat", State: llm.StateUnloaded, OwnerOnly: "llama-server has not started yet"}
	unchecked, gaps := idle, idle
	unchecked.OwnerOnly, unchecked.Sandbox = "its sandbox was not checked yet", &llm.SandboxStatus{Kind: llm.KindBwrap, Socket: true}
	gaps.OwnerOnly, gaps.Sandbox = "the check of its sandbox found gaps: x", &llm.SandboxStatus{Kind: llm.KindBwrap, Checked: true, Failed: []string{"x"}}
	other.Pins = &llm.Pins{Model: []string{strings.Repeat("ab", 32)}}
	for name, c := range map[string]struct {
		st   node.Status
		want string // "": no package
	}{
		"serves":           {node.Status{Policy: on, LLM: []llm.Status{loaded}}, signed + "yes\n"},
		"no sandbox":       {node.Status{Policy: on, LLM: []llm.Status{gap}}, signed + "no, llama-server runs without a sandbox\n"},
		"revocation list":  {node.Status{Policy: on, LLM: []llm.Status{loaded}, Revocations: &node.RevStatus{OtherOwners: "refused", Reason: "no list yet"}}, signed + "no, no list yet\n"},
		"paused":           {node.Status{Policy: off, LLM: []llm.Status{loaded}}, signed + "no, the node is paused: user active\n"},
		"not started":      {node.Status{Policy: on, LLM: []llm.Status{idle}}, signed + "no, llama-server has not started yet\n"},
		"paused at start":  {node.Status{Policy: off, LLM: []llm.Status{idle}}, signed + "no, the node is paused: user active\n"},
		"paused, loading":  {node.Status{Policy: off, LLM: []llm.Status{unchecked}}, signed + "no, the node is paused: user active\n"},
		"paused, sandbox":  {node.Status{Policy: off, LLM: []llm.Status{gap}}, signed + "no, llama-server runs without a sandbox\n"},
		"paused, gaps":     {node.Status{Policy: off, LLM: []llm.Status{gaps}}, signed + "no, the check of its sandbox found gaps: x\n"},
		"loads":            {node.Status{Policy: on, LLM: []llm.Status{{ID: "chat", State: llm.StateLoading}}}, signed + "no, it is not loaded yet\n"},
		"no memory":        {node.Status{Policy: on, LLM: []llm.Status{{ID: "chat", State: llm.StateError, Error: "not enough memory", OwnerOnly: "not started"}}}, signed + "no, not enough memory\n"},
		"no llama-server":  {node.Status{Policy: on, Models: []node.ModelStatus{{ID: "chat", State: "unloaded", Error: "no llama-server"}}}, signed + "no, no llama-server\n"},
		"not signed":       {node.Status{Policy: on, LLM: []llm.Status{{ID: "plain", OwnerOnly: "its package is not signed"}}}, "    package: plain v1.2, not signed\n    others may use it: no, its package is not signed\n"},
		"paused, unsigned": {node.Status{Policy: off, LLM: []llm.Status{{ID: "plain", OwnerOnly: "its package is not signed"}}}, "    package: plain v1.2, not signed\n    others may use it: no, its package is not signed\n"},
		"hides an entry":   {node.Status{Policy: on, LLM: []llm.Status{loaded, idle}}, signed + "yes\n"},
		"no llama-server, hides an entry": {node.Status{Policy: on, LLM: []llm.Status{{ID: "chat", State: llm.StateUnloaded}},
			Models: []node.ModelStatus{{ID: "chat", State: "unloaded", Error: "no llama-server"}}}, signed + "no, no llama-server\n"},
		"config.json":  {node.Status{Policy: on, LLM: []llm.Status{{ID: "mine", State: llm.StateLoaded, Pins: pins}}}, ""},
		"same id":      {node.Status{Policy: on, LLM: []llm.Status{other}}, ""},
		"same id, url": {node.Status{Policy: on, LLM: []llm.Status{{ID: "chat", State: llm.StateLoaded}}}, ""},
	} {
		c.st.PID, c.st.UpdatedAt = os.Getpid(), time.Now()
		if err := config.WriteJSON(filepath.Join(p.State, "status.json"), c.st); err != nil {
			t.Fatal(err)
		}
		out := status(t)
		if !strings.Contains(out, c.want) || strings.Count(out, "others may use it") != strings.Count(c.want, "others may use it") || !strings.Contains(out, "Chat:     llama-server models") ||
			strings.Contains(out, "p50 0.0 ms") {
			t.Errorf("%s:\n%s", name, out)
		}
	}
}
