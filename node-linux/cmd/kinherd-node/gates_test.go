// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kinherd.dev/hub/node-linux/internal/llm"
)

func TestParseRecipeRef(t *testing.T) {
	if id, v, err := parseRecipeRef("linux-qwen2.5-1.5b@3"); err != nil || id != "linux-qwen2.5-1.5b" || v != 3 {
		t.Fatal(id, v, err)
	}
	if id, v, err := parseRecipeRef(""); err != nil || id != "" || v != 0 {
		t.Fatal(id, v, err)
	}
	for _, bad := range []string{"x", "x@", "@1", "x@0", "x@one"} {
		if _, _, err := parseRecipeRef(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestPerSlotContext(t *testing.T) {
	for _, c := range []struct {
		cfg  llm.Config
		want int
	}{{llm.Config{}, 4096}, {llm.Config{ContextSize: 8192, Parallel: 2}, 4096}, {llm.Config{ContextSize: 32768}, 32768}} {
		if got := perSlotContext(c.cfg); got != c.want {
			t.Errorf("%+v: %d, want %d", c.cfg, got, c.want)
		}
	}
	if isHex64("ABC") || !isHex64("e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855") {
		t.Fatal("isHex64")
	}
}

func TestPrintSandbox(t *testing.T) {
	var b bytes.Buffer
	printSandbox(&b, &llm.SandboxStatus{Mode: "auto", Kind: "systemd", Socket: true, Active: []string{"a", "b"}, Missing: []string{"c"}})
	if got := b.String(); got != "    sandbox: systemd, unix socket (mode auto)\n      active: a; b\n      not applied: c\n" {
		t.Errorf("%q", got)
	}
	b.Reset()
	printSandbox(&b, &llm.SandboxStatus{Mode: "auto", Kind: "none", Missing: []string{"not sandboxed"}})
	if !strings.HasPrefix(b.String(), "    sandbox: NONE (none) (mode auto)") {
		t.Errorf("%q", b.String())
	}
	b.Reset()
	printSandbox(&b, nil)
	if b.Len() != 0 {
		t.Error("nil printed")
	}
}

func TestSandboxWarnings(t *testing.T) {
	got := sandboxWarnings([]llm.Status{
		{ID: "a", OwnerOnly: "llama-server runs without a sandbox", Sandbox: &llm.SandboxStatus{Kind: llm.KindNone, Mode: llm.SandboxAuto}},
		{ID: "b", Sandbox: &llm.SandboxStatus{Kind: llm.KindSystemd, Checked: true, Socket: true}},
		{ID: "c", OwnerOnly: "llama-server has not started yet"},
		{ID: "d", OwnerOnly: "llama-server shares the host's network (no unix socket support)", Sandbox: &llm.SandboxStatus{Kind: llm.KindBwrap}}})
	if len(got) != 2 || !strings.HasPrefix(got[0], "WARNING:  chat model a runs WITHOUT A SANDBOX") ||
		!strings.Contains(got[1], "chat model d is not fully sandboxed (llama-server shares the host's network") {
		t.Fatalf("%q", got)
	}
}

// The gates send the engine's API key only to a unix socket of this user: not a plain file, not a symlink.
func TestDialSocketChecksTheEnginePeer(t *testing.T) {
	d, err := os.MkdirTemp("", "gs")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(d)
	sock := filepath.Join(d, "s")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() { // connections stay open: the peer is read after the dial
		var open []net.Conn
		defer func() {
			for _, c := range open {
				c.Close()
			}
		}()
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			open = append(open, c)
		}
	}()
	ctx := context.Background()
	if c, err := dialSocket(ctx, sock, false, 0); err != nil { // another server: a socket of this user is enough
		t.Fatal(err)
	} else {
		c.Close()
	}
	if c, err := dialSocket(ctx, sock, true, os.Getpid()); err != nil { // the listener is this process
		t.Fatal(err)
	} else {
		c.Close()
	}
	if _, err := dialSocket(ctx, sock, true, os.Getpid()+1); err == nil || !strings.Contains(err.Error(), "not the node's llama-server") {
		t.Fatalf("another process's socket accepted: %v", err)
	}
	if _, err := dialSocket(ctx, sock, true, 0); err == nil {
		t.Fatal("accepted without a known engine process")
	}
}

func TestOwnSocket(t *testing.T) {
	d, err := os.MkdirTemp("", "gs") // short: socket paths are limited to about 100 bytes
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(d)
	sock := filepath.Join(d, "s")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err := ownSocket(sock); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(d, "l")
	if err := os.Symlink(sock, link); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(d, "f")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{link, file, filepath.Join(d, "missing")} {
		if ownSocket(p) == nil {
			t.Errorf("%s accepted", p)
		}
	}
}
