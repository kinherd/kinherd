// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"context"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/node-linux/internal/guest"
	"kinherd.dev/hub/node-linux/internal/hub"
	"kinherd.dev/hub/node-linux/internal/llm"
	"kinherd.dev/hub/node-linux/internal/node"
)

// script returns the statuses in order, repeating the last one.
func script(steps ...func() (node.Status, bool)) Read {
	i := 0
	return func() (node.Status, bool) {
		s := steps[min(i, len(steps)-1)]
		i++
		return s()
	}
}

func TestWaitOnlineAndLoaded(t *testing.T) {
	start := time.Now()
	stale := node.Status{StartedAt: start.Add(-time.Hour), Link: hub.LinkStatus{State: hub.StateConnected}}
	conn := node.Status{StartedAt: start, Link: hub.LinkStatus{State: hub.StateBackoff, LastError: "dial: refused"}}
	pend := node.Status{StartedAt: start, Link: hub.LinkStatus{State: hub.StateConnected, Pending: true}}
	loading := node.Status{StartedAt: start, Link: hub.LinkStatus{State: hub.StateConnected}, Policy: guest.Decision{Serving: true, Reason: "serving"},
		LLM: []llm.Status{{ID: "qwen", State: llm.StateLoading}}}
	ready := loading
	ready.LLM = []llm.Status{{ID: "qwen", State: llm.StateLoaded}}
	ready.Models = []node.ModelStatus{{ID: "efficientnet", State: "loaded"}, {ID: "off", State: "unloaded"}}
	var said []string
	r, err := Wait(context.Background(), script(
		func() (node.Status, bool) { return node.Status{}, false },
		func() (node.Status, bool) { return stale, true },
		func() (node.Status, bool) { return conn, true },
		func() (node.Status, bool) { return pend, true },
		func() (node.Status, bool) { return loading, true },
		func() (node.Status, bool) { return ready, true },
	), start, []string{"qwen"}, time.Millisecond, func(s string) { said = append(said, s) })
	if err != nil || !r.Online || r.Paused != "" || strings.Join(r.Models, ",") != "efficientnet,qwen (chat)" {
		t.Fatalf("%+v %v", r, err)
	}
	all := strings.Join(said, "\n")
	for _, want := range []string{"waiting for the node to start", "last error: dial: refused", "approve it on the hub's Nodes page", "loading [qwen]"} {
		if !strings.Contains(all, want) {
			t.Fatalf("missing %q in\n%s", want, all)
		}
	}
	if strings.Count(all, "waiting for the node to start") != 1 {
		t.Fatalf("repeated messages:\n%s", all)
	}
}

func TestWaitPausedAndFailed(t *testing.T) {
	resume := time.Now().Add(10 * time.Minute)
	paused := node.Status{StartedAt: time.Now(), Link: hub.LinkStatus{State: hub.StateConnected},
		Policy: guest.Decision{Serving: false, Reason: "the machine is in use", ResumeAt: resume}}
	r, err := Wait(context.Background(), script(func() (node.Status, bool) { return paused, true }), time.Time{}, []string{"m"}, time.Millisecond, nil)
	if err != nil || !r.Online || r.Paused != "the machine is in use" || !r.ResumeAt.Equal(resume) {
		t.Fatalf("paused: %+v %v", r, err)
	}
	failed := node.Status{StartedAt: time.Now(), Link: hub.LinkStatus{State: hub.StateConnected}, Policy: guest.Decision{Serving: true, Reason: "serving"},
		LLM: []llm.Status{{ID: "m", State: llm.StateError, Error: "llama-server not found"}}}
	r, err = Wait(context.Background(), script(func() (node.Status, bool) { return failed, true }), time.Time{}, []string{"m"}, time.Millisecond, nil)
	if err != nil || r.Failed["m"] != "llama-server not found" {
		t.Fatalf("failed: %+v %v", r, err)
	}
}

func TestWaitTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	pend := node.Status{StartedAt: time.Now(), Link: hub.LinkStatus{State: hub.StateConnected, Pending: true}}
	r, err := Wait(ctx, script(func() (node.Status, bool) { return pend, true }), time.Time{}, nil, time.Millisecond, nil)
	if err == nil || !r.Pending || r.Online || !strings.Contains(err.Error(), "Nodes page") {
		t.Fatalf("%+v %v", r, err)
	}
}
