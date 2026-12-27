// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"kinherd.dev/hub/node-linux/internal/hub"
	"kinherd.dev/hub/node-linux/internal/node"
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

// The trial requires the sealing keys only when the running node had them open (update.TrialKeysEnv); then keys that
// did not open fail it at once with exit 3, even when the hub is not reachable: a defect of the new version, marked
// bad, not an outage to retry.
func TestTrialCheckSealingKeys(t *testing.T) {
	up := node.Status{Link: hub.LinkStatus{State: hub.StateConnected, ReachedHub: true}}
	down := node.Status{Link: hub.LinkStatus{State: hub.StateBackoff, LastError: "cannot connect: dial tcp: connection refused"}}
	held := "unavailable: sealing keys in use by another kinherd-node process (resource temporarily unavailable)"
	keys := trialNeeds{keys: true}
	cases := []struct {
		name  string
		st    node.Status
		keys  string
		need  trialNeeds
		ok    bool
		fatal bool
	}{
		{"keys opened", up, node.KeysOpen, keys, true, false},
		{"keys did not open", up, held, keys, false, true},
		{"keys did not open, hub unreachable", down, held, keys, false, true},
		{"sealing off in the trial", up, node.KeysOff, keys, false, true},
		{"keys not tried yet", up, "", keys, false, false},
		{"running node had no keys", up, held, trialNeeds{}, true, false},
		{"keys opened, not connected", down, node.KeysOpen, keys, false, false},
		{"malformed key file", up, node.KeysUnavailable + "/c/sealing.json: malformed", keys, false, true},
		{"disk full: passes on the other checks", up, node.KeysUnprovable + "write /c/.sealing.json.1: no space left on device", keys, true, false},
		{"read-only: passes on the other checks", up, node.KeysUnprovable + "open /c/sealing.lock: read-only file system", keys, true, false},
		{"lock busy: passes on the other checks", up, node.KeysUnprovable + "sealing keys in use by another kinherd-node process", keys, true, false},
		{"disk full, not connected: not fatal", down, node.KeysUnprovable + "no space left on device", keys, false, false},
	}
	for _, c := range cases {
		why, fatal := trialCheck(c.st, c.keys, nil, c.need)
		if (why == "") != c.ok || fatal != c.fatal {
			t.Errorf("%s: why %q fatal %v, want ok %v fatal %v", c.name, why, fatal, c.ok, c.fatal)
		}
		if c.fatal && !strings.Contains(why, "sealing keys did not open") {
			t.Errorf("%s: message %q", c.name, why)
		}
	}
}

// The two ends of the keys requirement: the running node asks only when its keys are open, and the trial reads the
// variable Trial sets.
func TestTrialKeysWiring(t *testing.T) {
	for state, want := range map[string]bool{node.KeysOpen: true, "": false, node.KeysOff: false,
		node.KeysUnprovable + "x": false, node.KeysUnavailable + "x": false} {
		if got := keysRequired(state); got != want {
			t.Errorf("keysRequired(%q) = %v, want %v", state, got, want)
		}
	}
	for v, want := range map[string]bool{"1": true, "": false, "0": false} {
		t.Setenv(update.TrialKeysEnv, v)
		if got := trialNeedsKeys(); got != want {
			t.Errorf("%s=%q: trialNeedsKeys %v, want %v", update.TrialKeysEnv, v, got, want)
		}
	}
}
