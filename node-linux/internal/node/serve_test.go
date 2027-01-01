// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"kinherd.dev/hub/node-linux/internal/hub"
	"kinherd.dev/hub/node-linux/internal/jobkey"
	"kinherd.dev/hub/node-linux/internal/probe"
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
	if n.link.Load().JobKeys == nil {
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
	if got := held.SealingKeys(); !strings.HasPrefix(got, KeysUnprovable) {
		t.Fatalf("held keys: %q, want %q…", got, KeysUnprovable)
	}

	bad := testNode(t) // a key file this version cannot use: a defect
	if err := os.WriteFile(filepath.Join(bad.Paths.Config, jobkey.FileName), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	serve(bad)
	if got := bad.SealingKeys(); !strings.HasPrefix(got, KeysUnavailable) {
		t.Fatalf("malformed key file: %q, want %q…", got, KeysUnavailable)
	}

	if os.Geteuid() != 0 { // root ignores the mode
		ro := testNode(t) // the config directory is not writable: the machine, not the binary
		if err := os.Chmod(ro.Paths.Config, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(ro.Paths.Config, 0o700) })
		serve(ro)
		if got := ro.SealingKeys(); !strings.HasPrefix(got, KeysUnprovable) {
			t.Fatalf("read-only config dir: %q, want %q…", got, KeysUnprovable)
		}
	}

	t.Setenv("AIGW_SEALING", "off")
	off := testNode(t)
	serve(off)
	if got := off.SealingKeys(); got != KeysOff {
		t.Fatalf("sealing off: %q, want %q", got, KeysOff)
	}
}

// Errors of the machine (lock held elsewhere, disk full, read-only, quota, permission) are told apart from the rest
// however jobkey wraps them.
func TestKeysFailedClasses(t *testing.T) {
	path := func(e error) error {
		return fmt.Errorf("sealing: %w", &fs.PathError{Op: "write", Path: "/c/.sealing.json.1", Err: e})
	}
	for _, c := range []struct {
		err  error
		want string
	}{
		{path(syscall.ENOSPC), KeysUnprovable},
		{path(syscall.EROFS), KeysUnprovable},
		{path(syscall.EDQUOT), KeysUnprovable},
		{path(syscall.EACCES), KeysUnprovable},
		{fmt.Errorf("sealing keys in use by another kinherd-node process (%w)", syscall.EWOULDBLOCK), KeysUnprovable},
		{errors.New("/c/sealing.json: malformed (delete it to create new sealing keys; clients must re-pin the node)"), KeysUnavailable},
		{path(syscall.EINVAL), KeysUnavailable},
	} {
		if got := keysFailed(c.err); !strings.HasPrefix(got, c.want) || !strings.HasSuffix(got, c.err.Error()) {
			t.Errorf("%v: %q, want %q…", c.err, got, c.want)
		}
	}
}

// The command asks for the status and brings the benchmark results while Serve sets the link up (the race detector
// tells when they meet).
func TestStatusWhileServeStarts(t *testing.T) {
	t.Setenv("AIGW_SEALING", "off")
	t.Setenv("AIGW_MDNS", "off")
	n := testNode(t)
	n.Creds.WSURL = "ws://127.0.0.1:1/v1/nodes/connect"
	n.Creds.Pin.Link = hub.Origin(n.Creds.WSURL)
	n.Settings.SendProbe, n.Probe = true, &probe.Probe{}
	ctx, cancel := context.WithCancel(context.Background())
	asked := make(chan struct{})
	go func() {
		defer close(asked)
		for n.Status().Link.State == "" && ctx.Err() == nil {
			n.SetProbe(&probe.Probe{})
		}
		cancel()
	}()
	if err := n.Serve(ctx); err != nil {
		t.Fatal(err)
	}
	<-asked
}
