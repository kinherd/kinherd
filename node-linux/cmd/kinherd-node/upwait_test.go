// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"testing"
	"time"

	"kinherd.dev/hub/node-linux/internal/guest"
	"kinherd.dev/hub/node-linux/internal/hub"
	"kinherd.dev/hub/node-linux/internal/llm"
	"kinherd.dev/hub/node-linux/internal/node"
	"kinherd.dev/hub/node-linux/internal/setup"
)

// A second `up` (unit unchanged, service already active, nothing added) does not restart the node: the node that
// has run for an hour must count as online at once, not be waited for until the timeout.
func TestUpWaitCountsNodeThatWasNotRestarted(t *testing.T) {
	before := time.Now()
	old := node.Status{StartedAt: before.Add(-time.Hour), Link: hub.LinkStatus{State: hub.StateConnected},
		Policy: guest.Decision{Serving: true, Reason: "serving"}, LLM: []llm.Status{{ID: "qwen", State: llm.StateLoaded}}}
	read := func() (node.Status, bool) { return old, true }

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	r, err := setup.Wait(ctx, read, waitSince(false, before), []string{"qwen"}, time.Millisecond, nil)
	if err != nil || !r.Online {
		t.Fatalf("not restarted: %+v %v", r, err)
	}

	// restarted: the old process's status must not count
	ctx2, cancel2 := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel2()
	if _, err := setup.Wait(ctx2, read, waitSince(true, before), []string{"qwen"}, time.Millisecond, nil); err == nil {
		t.Fatal("restarted: the status of the node from before the restart was counted")
	}
}
