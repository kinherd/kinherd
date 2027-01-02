// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/hub"
	"kinherd.dev/hub/node-linux/internal/llm"
	"kinherd.dev/hub/node-linux/internal/pkg"
	"kinherd.dev/hub/node-linux/internal/probe"
	"kinherd.dev/hub/node-linux/internal/trust"
)

// Chat models: config.json's (n.llms) and those of the installed chat packages (slot.chat). Both run as an llm.Server; a
// package's has its digests from the signed manifest, and only it is offered to other owners (docs/LLM.md, "A chat model
// from a package").

// totalMB is the machine's RAM (0: not known), newServer makes a chat model's server; tests replace them.
var (
	totalMB   = func() int { return probe.MemoryNow(probe.LiveEnv("")).TotalMB }
	newServer = llm.New
)

var errNoLlamaServer = errors.New("no llama-server on this machine: install llama.cpp (docs/LLM.md), then restart the node")

// ChatConfig is what the node runs the chat package p with: the signed manifest's settings and digests, and the
// llama-server of the first config.json entry that names one (with its pins, its sandbox and keepLoadedWhenPaused), else
// the installed one that find returns ("" for none).
func ChatConfig(p *pkg.Package, entries []llm.Config, find func() string) (llm.Config, error) {
	m := p.Manifest
	s := m.LLM
	c := llm.Config{ID: m.ID, Name: m.Name, Version: m.Version, MemoryMB: m.MemoryMB, Model: p.ModelPath(), SHA256: llm.Hashes{m.SHA256},
		ContextSize: s.ContextSize, Threads: s.Threads, Tools: true}
	if c.ContextSize == 0 {
		c.ContextSize = 4096
	}
	if c.MaxTokens = s.MaxTokens; c.MaxTokens == 0 {
		c.MaxTokens = min(4096, c.ContextSize)
	}
	if s.Lora != "" {
		c.Lora, c.LoraSHA256, c.LoraScale = p.LoraPath(), s.LoraSHA256, s.LoraScale
	}
	if s.Batch > 0 {
		c.Args = append(c.Args, "--batch-size", fmt.Sprint(s.Batch))
	}
	if s.KVType != "f16" {
		c.Args = append(c.Args, "--cache-type-k", "q8_0", "--cache-type-v", "q8_0", "--flash-attn", "on") // a q8_0 cache needs flash attention
	}
	for _, e := range entries {
		if e.Binary != "" {
			c.Binary, c.BinarySHA256, c.LibrarySHA256, c.Runtime = e.Binary, e.BinarySHA256, e.LibrarySHA256, e.Runtime
			c.Sandbox, c.SandboxReadPaths, c.KeepLoadedWhenPaused = e.Sandbox, e.SandboxReadPaths, e.KeepLoadedWhenPaused
			break
		}
	}
	if c.Binary == "" {
		if c.Binary = find(); c.Binary == "" {
			return c, errNoLlamaServer
		}
	}
	return c, c.Check()
}

// PackageChats are the installed chat packages as the node runs them, without those it does not load.
func PackageChats(paths config.Paths, s config.Settings, creds *config.Credentials, find func() string) ([]llm.Config, error) {
	if creds == nil {
		creds = &config.Credentials{}
	}
	keys, err := trust.NewKeyring(startTrust(paths, creds, nil).Keys)
	if err != nil {
		return nil, fmt.Errorf("trusted publishers: %w", err)
	}
	pkgs, _ := pkg.Scan(paths.Models(), keys, s.RequireSignature)
	var out []llm.Config
	for _, p := range pkgs {
		if p.Manifest.Task != pkg.TaskChat {
			continue
		}
		if c, err := ChatConfig(p, s.LLM, find); err == nil {
			out = append(out, c)
		}
	}
	return out, nil
}

// newLLM is the server of chat model c, with its first-use pins in the file pins of the state directory.
func (n *Node) newLLM(c llm.Config, pins string) *llm.Server {
	l := newServer(c, n.Log)
	l.NodeDirs = []string{n.Paths.Config, n.Paths.Data, n.Paths.State}
	l.OtherOwner = hub.OtherOwner
	l.NodeMemMB = n.Settings.NodeMemoryMB(n.Paths.ModelsInNode())
	if n.Paths.State != "" {
		l.PinFile = filepath.Join(n.Paths.State, pins)
	}
	return l
}

// installChat makes the chat package of s a model of its own. Without a llama-server it stays installed and says why.
func (n *Node) installChat(s *slot) {
	m := s.pkg.Manifest
	c, err := ChatConfig(s.pkg, n.Settings.LLM, n.FindLlamaServer)
	if err != nil {
		s.err = err.Error()
		n.Log.Warn("model not loaded", "model", m.ID, "reason", s.err)
	} else {
		l := n.newLLM(c, llm.PackagePinFileName)
		l.Package = true
		if s.pkg.SignedBy == "" {
			l.OwnerOnly = "its package is not signed"
		}
		l.FreeMB = func() int { return n.chatMemoryMB(l) }
		s.chat, s.state = l, "loaded"
		n.Log.Info("chat package installed", "model", m.ID, "version", m.Version, "llama-server", c.Binary)
		if note := phoneOnlyNote(m); note != "" {
			n.Log.Info("chat package: "+note, "model", m.ID)
		}
	}
	n.mu.Lock()
	n.slots[m.ID] = s
	n.runChatLocked(s)
	n.mu.Unlock()
	n.activate()
}

// phoneOnlyNote names the manifest's settings that only the app uses ("" without any).
func phoneOnlyNote(m *pkg.Manifest) string {
	if len(m.LLM.PhoneOnly) == 0 {
		return ""
	}
	return "llm." + strings.Join(m.LLM.PhoneOnly, ", llm.") + " not used on this node (for phones)"
}

// runChatLocked supervises the chat model of s until unload or the end of Serve, which starts the ones from before it
// (n.mu held).
func (n *Node) runChatLocked(s *slot) {
	if s.chat == nil || n.chatRuns == nil {
		return
	}
	ctx, cancel := context.WithCancel(n.work)
	done := make(chan struct{})
	s.stopChat = func() { cancel(); <-done }
	wg := n.chatRuns
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(done)
		s.chat.Run(ctx)
	}()
}

// runChats starts the chat packages' models in wg, now and when they are installed; nil: no more of them.
func (n *Node) runChats(wg *sync.WaitGroup) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.chatRuns = wg
	for _, s := range n.slots {
		n.runChatLocked(s)
	}
}

// unloadChat ends the llama-server of s; no request reaches it from here on.
func (n *Node) unloadChat(s *slot) {
	n.mu.Lock()
	s.gone.Store(true)
	s.chat.SetActive(false)
	stop := s.stopChat
	n.mu.Unlock()
	if stop != nil {
		stop()
	}
}

// chatsLocked are all chat models, the packages' first (n.mu held).
func (n *Node) chatsLocked() []*llm.Server {
	var out []*llm.Server
	for _, s := range n.sortedSlots() {
		if s.chat != nil {
			out = append(out, s.chat)
		}
	}
	return append(out, n.llms...)
}

func (n *Node) chats() []*llm.Server {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.chatsLocked()
}

// chat is the chat model id, and its slot when it comes from a package; a package of that id wins, whatever its task.
func (n *Node) chat(id string) (*llm.Server, *slot) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if s := n.slots[id]; s != nil {
		return s.chat, s
	}
	for _, l := range n.llms {
		if l.ID == id {
			return l, nil
		}
	}
	return nil, nil
}

// activate starts and stops the chat models as the policy, the packages, the trusted keys and the revocation list say
// now. A paused node gives a model's memory back unless told to keep it.
func (n *Node) activate() {
	n.mu.Lock()
	defer n.mu.Unlock()
	serving := n.serving.Load()
	for _, l := range n.chatsLocked() {
		l.SetActive((serving || l.KeepLoadedWhenPaused) && n.offersLocked(l))
	}
}

// chatMemoryMB is the memory l may use: what is free now, and never what another running chat model needs. The pages of
// a model file count as free although that model needs them.
func (n *Node) chatMemoryMB(l *llm.Server) int {
	free, total := availableMB(), totalMB()
	if free <= 0 || total <= 0 {
		return free
	}
	for _, o := range n.chats() {
		if o != l && o.Status().PID > 0 {
			total -= o.MemoryMB
		}
	}
	return max(1, min(free, total))
}
