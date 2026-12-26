// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"testing"

	"kinherd.dev/hub/node-linux/internal/hub"
	"kinherd.dev/hub/node-linux/internal/update"
)

// A hand-run trial that Ctrl-C or SIGTERM interrupted does not mark the release bad; a failed one does.
func TestHandRunTrialInterruptMarksNothing(t *testing.T) {
	dir := t.TempDir()
	up := &update.Updater{StateDir: dir}
	interrupted := fmt.Errorf("trial: %w", update.ErrTrialInterrupted)
	if err := trialFailed(up, "0.3.9", interrupted); !errors.Is(err, update.ErrTrialInterrupted) {
		t.Fatalf("got %v, want the interrupt back", err)
	}
	if bad := update.LoadState(dir).Bad; len(bad) != 0 {
		t.Fatalf("interrupted trial marked bad: %v", bad)
	}
	if err := trialFailed(up, "0.3.9", nil); err != nil {
		t.Fatalf("passed trial: %v", err)
	}
	if err := trialFailed(up, "0.3.9", errors.New("not connected to the hub")); err == nil {
		t.Fatal("failed trial: no error")
	}
	if _, ok := update.LoadState(dir).Bad["0.3.9"]; !ok {
		t.Fatalf("failed trial not marked bad: %v", update.LoadState(dir).Bad)
	}
}

// Only a trial that never reached the hub's public URL at the network level exits with the retryable code.
func TestTrialExitCodes(t *testing.T) {
	cases := []struct {
		link hub.LinkStatus
		want int
	}{
		{hub.LinkStatus{State: hub.StateBackoff, LastError: "cannot connect: dial tcp: connection refused"}, update.TrialExitUnreachable},
		{hub.LinkStatus{State: hub.StateBackoff, LastError: "cannot connect: tls: pin mismatch", ReachedHub: true}, 3},
		{hub.LinkStatus{State: hub.StateConnected, ReachedHub: true}, 3}, // connected, but no model or runtime
		{hub.LinkStatus{State: hub.StateConnecting}, 3},                  // nothing known yet: not an outage
	}
	for i, c := range cases {
		if got := trialExit(c.link); got != c.want {
			t.Errorf("case %d %+v: exit %d, want %d", i, c.link, got, c.want)
		}
	}
}
