// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"time"

	"kinherd.dev/hub/node-linux/internal/hub"
	"kinherd.dev/hub/node-linux/internal/llm"
	"kinherd.dev/hub/node-linux/internal/node"
)

// Report is where Wait stopped.
type Report struct {
	Online   bool              // the hub welcomed the node and it is not pending approval
	Pending  bool              // connected, waiting for approval on the hub's Nodes page
	Paused   string            // the guest policy's reason when the node is online but not serving
	ResumeAt time.Time         // earliest resume of a paused node if nothing changes
	Models   []string          // models the node serves (offered to the hub), sorted
	Failed   map[string]string // chat models among want that failed to start, with the node's error
}

// Read returns the node's status.json and whether a node process is behind it.
type Read func() (node.Status, bool)

// Wait polls the node's status until the hub has welcomed it (connected, not pending) and every chat model in
// want is loaded or failed, the guest policy pauses it (models load only while it serves), or ctx ends. Statuses
// of a node started before since are ignored (the one that ran before a restart). say gets each change once.
func Wait(ctx context.Context, read Read, since time.Time, want []string, poll time.Duration, say func(string)) (Report, error) {
	last := ""
	tell := func(s string) {
		if s != last && say != nil {
			say(s)
		}
		last = s
	}
	var r Report
	for {
		st, running := read()
		switch {
		case !running || st.StartedAt.Before(since.Add(-time.Second)):
			tell("waiting for the node to start…")
		case st.Link.State != hub.StateConnected:
			msg := "connecting to the hub…"
			if st.Link.LastError != "" {
				msg = "connecting to the hub… (last error: " + st.Link.LastError + ")"
			}
			tell(msg)
		case st.Link.Pending:
			r.Pending = true
			tell("connected; the hub has not approved this node yet: approve it on the hub's Nodes page")
		default:
			r = Report{Online: true, Models: Served(st)}
			if st.Policy.Reason == "" { // the first policy decision is still to come
				tell("online; waiting for the guest policy's first decision…")
				break
			}
			if !st.Policy.Serving {
				r.Paused, r.ResumeAt = st.Policy.Reason, st.Policy.ResumeAt
				return r, nil
			}
			missing, failed := pending(st, want)
			r.Failed = failed
			if len(missing) == 0 {
				return r, nil
			}
			tell(fmt.Sprintf("online; loading %v…", missing))
		}
		select {
		case <-ctx.Done():
			return r, fmt.Errorf("gave up waiting: %s", last)
		case <-time.After(poll):
		}
	}
}

// Served lists the models a node's status says it offers: loaded packages and loaded chat models.
func Served(st node.Status) []string {
	var out []string
	for _, m := range st.Models {
		if m.State == llm.StateLoaded {
			out = append(out, m.ID)
		}
	}
	for _, m := range st.LLM {
		if m.State == llm.StateLoaded {
			out = append(out, m.ID+" (chat)")
		}
	}
	sort.Strings(out)
	return out
}

// NotConfigured lists the chat models of want the running node did not find in config.json when it started: it will
// not load them before a restart.
func NotConfigured(st node.Status, want []string) (ids []string) {
	for _, id := range want {
		if !slices.ContainsFunc(st.LLM, func(m llm.Status) bool { return m.ID == id }) {
			ids = append(ids, id)
		}
	}
	return ids
}

func pending(st node.Status, want []string) (missing []string, failed map[string]string) {
	by := map[string]llm.Status{}
	for _, m := range st.LLM {
		by[m.ID] = m
	}
	for _, id := range want {
		m, ok := by[id]
		switch {
		case ok && m.State == llm.StateLoaded:
		case ok && m.State == llm.StateError:
			if failed == nil {
				failed = map[string]string{}
			}
			failed[id] = m.Error
		default:
			missing = append(missing, id)
		}
	}
	return missing, failed
}
