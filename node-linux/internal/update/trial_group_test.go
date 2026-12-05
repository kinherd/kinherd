// SPDX-License-Identifier: Apache-2.0

package update

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// childScript is a node binary whose trial starts a child that shares its output and writes its pid next to the
// binary; the trial itself then waits for the child (TRIAL_WAIT set) or exits 0 at once.
var childScript = []byte("#!/bin/sh\nif [ \"$1\" = version ]; then echo 0.2.0; exit 0; fi\n" +
	"sleep 30 &\necho $! > \"$(dirname \"$0\")/child-pid\"\n[ -z \"$TRIAL_WAIT\" ] || wait\nexit 0\n")

// The trial's children do not outlive it: a stop ends the trial at once, not when a child that keeps the output pipe
// exits, and a trial that succeeds leaves no child running.
func TestTrialEndsItsChildren(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		env  []string
		stop bool
	}{
		{"stopped while the trial waits for its child", []string{"TRIAL_WAIT=1"}, true},
		{"trial succeeds and leaves a child", nil, false},
	} {
		t.Run(strings.ReplaceAll(tc.name, " ", "_"), func(t *testing.T) {
			f := setup(t, "0.1.0")
			f.serve(newFakeHub(t, f.priv, "0.2.0", map[string][]byte{"kinherd-node-linux-amd64": childScript}, nil))
			c, err := f.u.Check(ctx)
			if err != nil {
				t.Fatal(err)
			}
			s, err := f.u.Prepare(ctx, c)
			if err != nil {
				t.Fatal(err)
			}
			tctx, cancel := context.WithCancel(ctx)
			defer cancel()
			if tc.stop {
				time.AfterFunc(300*time.Millisecond, cancel)
			}
			start := time.Now()
			err = f.u.Trial(tctx, s, TrialOptions{Env: tc.env, Timeout: 20 * time.Second})
			d := time.Since(start)
			if tc.stop && !errors.Is(err, ErrTrialInterrupted) {
				t.Fatalf("want ErrTrialInterrupted, got %v", err)
			}
			if !tc.stop && err != nil {
				t.Fatalf("trial: %v", err)
			}
			if d > 1500*time.Millisecond {
				t.Fatalf("Trial returned after %s: it waited for the child that keeps its output", d.Round(100*time.Millisecond))
			}
			b, err := os.ReadFile(filepath.Join(filepath.Dir(s.Bin), "child-pid"))
			if err != nil {
				t.Fatal(err)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
			if err != nil || pid <= 1 {
				t.Fatalf("child pid %q", b)
			}
			deadline := time.Now().Add(2 * time.Second)
			for syscall.Kill(pid, 0) == nil { // a killed child stays a zombie of init only briefly
				if time.Now().After(deadline) {
					_ = syscall.Kill(pid, syscall.SIGKILL) // it is our child's child and still there: do not leave it running
					t.Fatalf("the trial's child %d is still running after Trial returned", pid)
				}
				time.Sleep(20 * time.Millisecond)
			}
		})
	}
}
