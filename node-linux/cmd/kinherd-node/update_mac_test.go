// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/hub"
	"kinherd.dev/hub/node-linux/internal/node"
	"kinherd.dev/hub/node-linux/internal/trust"
	"kinherd.dev/hub/node-linux/internal/update"
)

// newerRelease pairs a node with a hub that has release 9.9.9 for goos, and counts the downloads from it.
func newerRelease(t *testing.T, goos string) (p config.Paths, creds *config.Credentials, downloads *atomic.Int32) {
	t.Helper()
	p = pairedHome(t)
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	bin := []byte("#!/bin/sh\necho 9.9.9\n")
	sum := sha256.Sum256(bin)
	b, _ := json.Marshal(map[string]any{"type": "update", "schema": 1, "channel": "stable", "release": "node-v9.9.9", "version": "9.9.9",
		"publishedAt": "2026-11-19T12:00:00Z", "artifacts": []any{map[string]any{"name": "node", "kind": "node", "platform": goos + "-" + goruntime.GOARCH,
			"url": "/downloads/node-v9.9.9/node", "sha256": hex.EncodeToString(sum[:]), "size": len(bin)}}})
	doc, err := trust.ParseObject(b)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := trust.SignedBytes(doc)
	if err != nil {
		t.Fatal(err)
	}
	doc["signature"] = map[string]any{"keyId": trust.KeyID(pub), "sig": base64.StdEncoding.EncodeToString(ed25519.Sign(priv, signed))}
	manifest, _ := json.Marshal(doc)
	downloads = new(atomic.Int32)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/updates/manifest.json" {
			_, _ = w.Write(manifest)
			return
		}
		downloads.Add(1)
		_, _ = w.Write(bin)
	}))
	t.Cleanup(srv.Close)
	creds = &config.Credentials{Hub: srv.URL, WSURL: "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/nodes/connect", Token: "t",
		Pin: hub.Pin{Pair: srv.URL, Link: srv.URL}, Publishers: []trust.Key{{PublicKey: base64.StdEncoding.EncodeToString(pub)}}}
	if err := config.SaveCredentials(p, creds); err != nil {
		t.Fatal(err)
	}
	return p, creds, downloads
}

// A running node on a Mac only notes the newer version; on Linux the same call downloads it and hands it over.
func TestFollowReleases(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		p, creds, downloads := newerRelease(t, goos)
		up, why := newUpdater(goos, p, config.Defaults(), creds, slog.New(slog.DiscardHandler))
		if up == nil {
			t.Fatal(why)
		}
		ctx, stop := context.WithCancel(context.Background())
		var ready atomic.Int32
		done := make(chan struct{})
		go func() {
			defer close(done)
			followReleases(ctx, goos, up, update.LoopOptions{Every: time.Hour, Auto: true}, func(*update.Staged) { ready.Add(1); stop() })
		}()
		for end := time.Now().Add(20 * time.Second); update.LoadState(p.State).Available == ""; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%s: never found the newer version", goos)
			}
		}
		want := int32(1)
		if goos == "darwin" {
			want = 0
			time.Sleep(300 * time.Millisecond) // a download would begin at once
			stop()
		}
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Fatalf("%s: still waiting", goos)
		}
		stop()
		if downloads.Load() != want || ready.Load() != want {
			t.Errorf("%s: %d downloads, handed over %d times, want %d", goos, downloads.Load(), ready.Load(), want)
		}
	}
}

// `update` on a Mac shows the line and does nothing else: no download, no signal to the node that runs.
func TestUpdateCommandMac(t *testing.T) {
	p, creds, downloads := newerRelease(t, "darwin")
	running := exec.Command("sleep", "60")
	if err := running.Start(); err != nil {
		t.Fatal(err)
	}
	for _, x := range []struct {
		name string
		pid  int
	}{{"no node runs", 0}, {"a node runs", running.Process.Pid}} {
		st := node.Status{PID: x.pid, UpdatedAt: time.Now(), Link: hub.LinkStatus{State: hub.StateConnected}}
		if err := config.WriteJSON(filepath.Join(p.State, "status.json"), st); err != nil {
			t.Fatal(err)
		}
		if _, ok := runningNode(p); ok != (x.pid != 0) {
			t.Fatalf("%s: taken as running: %v", x.name, ok)
		}
		var err error
		out := captureStdout(t, func() { err = updateOn("darwin", nil) })
		want := "A Mac does not update itself. This line installs it and keeps the pairing and the settings:\n  curl -fsSL " + creds.Hub + "/install.sh | sh\nNo service starts the node here"
		if err != nil || !strings.Contains(out, want) {
			t.Errorf("%s: %v\n%s", x.name, err, out)
		}
	}
	if n := downloads.Load(); n != 0 {
		t.Errorf("%d downloads", n)
	}
	if _, err := os.Stat(filepath.Join(p.State, "update")); err == nil {
		t.Error("staged a release")
	}
	_ = running.Process.Kill()
	_ = running.Wait()
	if s := running.ProcessState.Sys().(syscall.WaitStatus).Signal(); s != syscall.SIGKILL {
		t.Errorf("the running node got %v", s)
	}
}
