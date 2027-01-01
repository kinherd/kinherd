// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/node"
)

// After a self-update the updater keeps <exe>.prev (and may leave <exe>.new); the installer puts the TFLite
// library in ~/.local/lib/aigw-node. Uninstall removes all of them, and nothing else in ~/.local.
func TestRemoveBinaryLeavesNoUpdaterFiles(t *testing.T) {
	home := t.TempDir()
	bin := filepath.Join(home, ".local", "bin")
	lib := filepath.Join(home, ".local", "lib", "aigw-node")
	other := filepath.Join(home, ".local", "lib", "other", "keep")
	for _, d := range []string{bin, lib, filepath.Dir(other)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	exe := filepath.Join(bin, "kinherd-node")
	for _, f := range []string{exe, exe + ".prev", exe + ".new", filepath.Join(lib, "libtensorflowlite_c.so"), filepath.Join(lib, "libtensorflowlite_c.so.prev"), other, filepath.Join(bin, "unrelated")} {
		if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(exe, filepath.Join(bin, "aigw-node")); err != nil {
		t.Fatal(err)
	}
	removeBinary(exe, home)
	for _, gone := range []string{exe, exe + ".prev", exe + ".new", filepath.Join(bin, "aigw-node"), lib} {
		if _, err := os.Lstat(gone); !os.IsNotExist(err) {
			t.Errorf("%s still there after uninstall (err %v)", gone, err)
		}
	}
	for _, kept := range []string{other, filepath.Join(bin, "unrelated")} {
		if _, err := os.Stat(kept); err != nil {
			t.Errorf("%s removed: %v", kept, err)
		}
	}
}

// The test binary started with this variable set only waits: a process with the command line the test gives it.
func init() {
	if w := os.Getenv("KINHERD_TEST_WAIT"); w != "" {
		if w == "busy" { // as a node with a running job: the second SIGTERM ends it
			c := make(chan os.Signal, 2)
			signal.Notify(c, syscall.SIGTERM)
			<-c
			<-c
			os.Exit(0)
		}
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	if os.Getenv("KINHERD_TEST_MAIN") != "" { // … or with this one is the program itself
		main()
		os.Exit(0)
	}
}

// Uninstall stops a node that was started by hand, and only a node: a process id in status.json that now belongs to
// another program is left alone.
func TestUninstallStopsOnlyTheNode(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	long := "/opt/" + strings.Repeat("long/", 40)
	for _, c := range []struct {
		argv []string
		stop bool
	}{
		{[]string{"kinherd-node", "run"}, true},
		{[]string{"/Users/x/My Tools/kinherd-node", "run", "--always"}, true},
		{[]string{long + "aigw-node-linux-arm64", "run"}, true},
		{[]string{"tail", "-f", "/Users/x/Library/Logs/kinherd-node.log"}, false},
		{[]string{"vim", "/src/kinherd-node/run.go"}, false},
		{[]string{"/usr/local/bin/kinherd-node", "status"}, false},
	} {
		t.Run(strings.Join(c.argv[len(c.argv)-2:], " "), func(t *testing.T) {
			p := pairedHome(t)
			cmd := &exec.Cmd{Path: exe, Args: c.argv, Env: append(os.Environ(), "KINHERD_TEST_WAIT=1")}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			gone := make(chan struct{})
			go func() { _ = cmd.Wait(); close(gone) }()
			defer func() { _ = cmd.Process.Kill(); <-gone }()
			if err := config.WriteJSON(filepath.Join(p.State, "status.json"), node.Status{PID: cmd.Process.Pid, UpdatedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
			if got := commandLine(cmd.Process.Pid); got != strings.Join(c.argv, " ") {
				t.Fatalf("command line %q", got)
			}
			quiet(t, func() error { return cmdUninstall([]string{"--yes"}) })
			stopped := false
			select {
			case <-gone:
				stopped = true
			case <-time.After(300 * time.Millisecond):
			}
			if stopped != c.stop {
				t.Fatalf("stopped %v, want %v", stopped, c.stop)
			}
			if _, err := os.Stat(p.Config); !os.IsNotExist(err) {
				t.Fatalf("%s is still there", p.Config)
			}
		})
	}
}

// A node that lets a job finish is told twice, so it is gone before its directories are deleted.
func TestUninstallDoesNotWaitForJobs(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	p := pairedHome(t)
	cmd := &exec.Cmd{Path: exe, Args: []string{"kinherd-node", "run"}, Env: append(os.Environ(), "KINHERD_TEST_WAIT=busy")}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	gone := make(chan error, 1)
	go func() { gone <- cmd.Wait() }()
	defer cmd.Process.Kill()
	time.Sleep(time.Second) // until it listens for the signal
	if err := config.WriteJSON(filepath.Join(p.State, "status.json"), node.Status{PID: cmd.Process.Pid, UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	quiet(t, func() error { return cmdUninstall([]string{"--yes"}) })
	select {
	case err := <-gone:
		if err != nil {
			t.Errorf("exit: %v", err)
		}
	case <-time.After(time.Second):
		t.Error("the node still runs")
	}
}
