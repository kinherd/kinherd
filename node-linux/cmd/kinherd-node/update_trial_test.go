// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"testing"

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
