// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"strings"
	"testing"

	"kinherd.dev/hub/node-linux/internal/hub"
	"kinherd.dev/hub/node-linux/internal/jobkey"
)

// The update trial starts right after Serve returns and opens the same sealing keys: Serve must release them.
func TestServeReleasesSealingKeys(t *testing.T) {
	t.Setenv("AIGW_SEALING", "")
	t.Setenv("AIGW_MDNS", "off")
	n := testNode(t)
	n.Creds.WSURL = "ws://127.0.0.1:1/v1/nodes/connect"
	n.Creds.Pin.Link = hub.Origin(n.Creds.WSURL)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := n.Serve(ctx); err != nil {
		t.Fatal(err)
	}
	if n.link.JobKeys == nil {
		t.Fatal("Serve opened no sealing keys")
	}
	keys, err := jobkey.Open(n.Paths.Config)
	if err != nil {
		t.Fatalf("sealing keys still held after Serve returned: %v", err)
	}
	keys.Close()
}

// SealingKeys reports how Serve's jobkey.Open went, so the update trial can require keys the running node had.
func TestServeReportsSealingKeys(t *testing.T) {
	t.Setenv("AIGW_MDNS", "off")
	serve := func(n *Node) {
		n.Creds.WSURL = "ws://127.0.0.1:1/v1/nodes/connect"
		n.Creds.Pin.Link = hub.Origin(n.Creds.WSURL)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := n.Serve(ctx); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("AIGW_SEALING", "")
	n := testNode(t)
	if got := n.SealingKeys(); got != "" {
		t.Fatalf("before Serve: %q", got)
	}
	serve(n)
	if got := n.SealingKeys(); got != KeysOpen {
		t.Fatalf("free keys: %q, want %q", got, KeysOpen)
	}

	held := testNode(t)
	other, err := jobkey.Open(held.Paths.Config) // another process holds the keys
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	serve(held)
	if got := held.SealingKeys(); !strings.HasPrefix(got, "unavailable: ") {
		t.Fatalf("held keys: %q, want unavailable", got)
	}

	t.Setenv("AIGW_SEALING", "off")
	off := testNode(t)
	serve(off)
	if got := off.SealingKeys(); got != KeysOff {
		t.Fatalf("sealing off: %q, want %q", got, KeysOff)
	}
}
