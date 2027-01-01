// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/guest"
	"kinherd.dev/hub/node-linux/internal/hub"
	"kinherd.dev/hub/node-linux/internal/llm"
	"kinherd.dev/hub/node-linux/internal/node"
)

// startNode runs `kinherd-node run` in the throw-away home of pairedHome against a hub that refuses every token;
// dials gets the token of each dial.
func startNode(t *testing.T) (p config.Paths, dials <-chan string, cmd *exec.Cmd, exited <-chan error) {
	t.Helper()
	p = pairedHome(t)
	tokens := make(chan string, 1000)
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/connect") {
			tokens <- strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		}
		http.Error(w, `{"error":{"code":"unauthorized"}}`, 401)
	}))
	t.Cleanup(h.Close)
	s := config.Defaults()
	s.BenchBudgetSec, s.Policy = 0, guest.Policy{MaxOtherCPUPercent: 1e6, CheckSeconds: 0.5}
	if err := config.SaveSettings(p, s); err != nil {
		t.Fatal(err)
	}
	ws := "ws" + strings.TrimPrefix(h.URL, "http") + "/v1/nodes/connect"
	if err := config.SaveCredentials(p, &config.Credentials{Hub: h.URL, WSURL: ws, Token: "sk-old", Pin: hub.Pin{Pair: h.URL, Link: hub.Origin(ws)}}); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	cmd = &exec.Cmd{Path: exe, Args: []string{"kinherd-node", "run"}, Env: append(os.Environ(), "KINHERD_TEST_MAIN=1", "AIGW_MDNS=off", "AIGW_SEALING=off"), Stderr: &out}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	c, gone := make(chan error, 1), make(chan struct{})
	go func() { c <- cmd.Wait(); close(gone) }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-gone
		if t.Failed() {
			t.Logf("the node said:\n%s", out.String())
		}
	})
	return p, tokens, cmd, c
}

func waitDial(t *testing.T, dials <-chan string, token string) {
	t.Helper()
	late := time.After(30 * time.Second)
	for {
		select {
		case got := <-dials:
			if got == token {
				return
			}
		case <-late:
			t.Fatalf("no dial with %s", token)
		}
	}
}

func waitExit(t *testing.T, exited <-chan error) {
	t.Helper()
	select {
	case err := <-exited:
		if err != nil {
			t.Fatalf("exit: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the node goes on")
	}
}

// A running node whose token the hub refuses takes a new pairing by itself, and ends with exit code 0 (no restart
// by the service manager) when the pairing is forgotten.
func TestRunFollowsThePairing(t *testing.T) {
	p, dials, _, exited := startNode(t)
	waitDial(t, dials, "sk-old")
	c, err := config.LoadCredentials(p)
	if err != nil {
		t.Fatal(err)
	}
	c.Token = "sk-new"
	if err := config.SaveCredentials(p, c); err != nil {
		t.Fatal(err)
	}
	waitDial(t, dials, "sk-new")
	for i := 0; i < 500; i++ { // the restarted node writes status.json while it dials
		if _, ok := runningNode(p); ok {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	out := captureStdout(t, func() {
		if err := cmdReset(nil); err != nil {
			t.Error(err)
		}
	})
	if !strings.Contains(out, "finishes its jobs and stops") {
		t.Errorf("reset says %q", out)
	}
	waitExit(t, exited)
	if _, err := os.Stat(filepath.Join(p.Config, "credentials.json")); !os.IsNotExist(err) {
		t.Errorf("the pairing is back: %v", err)
	}
}

func TestRunStopsAtSIGTERM(t *testing.T) {
	_, dials, cmd, exited := startNode(t)
	waitDial(t, dials, "sk-old")
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitExit(t, exited)
}

// The first SIGTERM stops the node but leaves its running jobs their time; the second one ends the wait.
func TestStopSignals(t *testing.T) {
	stopped := make(chan struct{})
	hurry := stopSignals(func() { close(stopped) })
	kill := func() {
		if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
	}
	kill()
	<-stopped
	select {
	case <-hurry:
		t.Fatal("no time for the running jobs")
	case <-time.After(300 * time.Millisecond):
	}
	kill()
	select {
	case <-hurry:
	case <-time.After(stopGrace() - time.Second):
		t.Fatal("still waiting after the second signal")
	}
}

// After `pair`, a node that started before it does not count as online.
func TestUpDoesNotCountTheOldPairing(t *testing.T) {
	p := pairedHome(t)
	c, err := config.LoadCredentials(p)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range []struct {
		paired time.Duration // before now
		online bool
	}{{time.Hour, true}, {time.Minute, false}} {
		c.PairedAt = time.Now().Add(-x.paired).UTC().Format(time.RFC3339)
		if err := config.SaveCredentials(p, c); err != nil {
			t.Fatal(err)
		}
		parent := os.Getppid() // a live process that is not this one
		st := node.Status{PID: parent, Version: Version, StartedAt: time.Now().Add(-30 * time.Minute), UpdatedAt: time.Now(), Link: hub.LinkStatus{State: hub.StateConnected},
			Policy: guest.Decision{Serving: true, Reason: "serving"}, LLM: []llm.Status{}}
		if err := config.WriteJSON(filepath.Join(p.State, "status.json"), st); err != nil {
			t.Fatal(err)
		}
		var upErr error
		out := captureStdout(t, func() { upErr = cmdUp([]string{"--yes", "--no-service", "--timeout", "1s"}) })
		if (upErr == nil) != x.online || strings.Contains(out, "Online:") != x.online {
			t.Errorf("paired %s ago: %v\n%s", x.paired, upErr, out)
		}
	}
}

func TestRestartNote(t *testing.T) {
	if got := restartNote(node.Status{PID: 7, Version: Version}, "restarts with the new pairing"); !strings.Contains(got, "(pid 7) finishes its jobs and restarts with the new pairing") {
		t.Error(got)
	}
	if got := restartNote(node.Status{PID: 7, Version: "0.3.1"}, "stops"); !strings.Contains(got, "is version 0.3.1: restart it now") || !strings.Contains(got, restartCommand()) {
		t.Error(got)
	}
}
