// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/guest"
	"kinherd.dev/hub/node-linux/internal/pkg"
)

func TestHolds(t *testing.T) {
	for cond, want := range map[string]bool{"<40": true, "<30": false, "<=35": true, ">=35": true, ">36": false, "35": true, " < 50 ": true, "x": false} {
		if holds(35, cond) != want {
			t.Errorf("holds(35, %q) != %v", cond, want)
		}
	}
	if httpBase("wss://ai.example.org/v1/nodes/connect") != "https://ai.example.org" || httpBase("ws://hub:8080/v1/nodes/connect") != "http://hub:8080" {
		t.Error("httpBase")
	}
}

func testNode(t *testing.T) *Node {
	n, err := New(config.Paths{Config: t.TempDir(), Data: t.TempDir(), State: t.TempDir()}, config.Defaults(), &config.Credentials{Token: "sk-x"},
		slog.New(slog.NewTextHandler(io.Discard, nil)), "test")
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestPausedNodeOffersNothing(t *testing.T) {
	n := testNode(t)
	n.slots["m"] = &slot{pkg: &pkg.Package{Manifest: &pkg.Manifest{ID: "m", Version: "1"}}, state: "error", err: "boom", sem: make(chan struct{}, 1)}
	n.SetDecision(guest.Decision{Serving: false, Reason: "on battery"})
	if m := n.Models(true); m == nil || len(m) != 0 {
		t.Errorf("paused models = %v", m)
	}
	st, body, retry := n.Run(context.Background(), "m", "image/jpeg", []byte{1})
	if st != 503 || retry != 30 || !strings.Contains(string(body), "on battery") {
		t.Errorf("paused run = %d %s %d", st, body, retry)
	}
	n.SetDecision(guest.Decision{Serving: true, Reason: "serving"})
	if st, _, _ := n.Run(context.Background(), "nope", "image/jpeg", []byte{1}); st != 404 {
		t.Errorf("unknown model = %d", st)
	}
	if st, _, _ := n.Run(context.Background(), "m", "image/jpeg", []byte{1}); st != 503 {
		t.Errorf("errored model = %d", st)
	}
	// a load failure is reported once as "fails", then not again within 6 h
	due := n.DueBenchmarks(false)
	if len(due) != 1 || due[0].Status != "fails" || due[0].Notes != "boom" || due[0].Backend != nil {
		b, _ := json.Marshal(due)
		t.Errorf("due = %s", b)
	}
	if again := n.DueBenchmarks(false); len(again) != 0 {
		t.Errorf("reported twice: %v", again)
	}
	if od := n.DueBenchmarks(true); len(od) != 1 {
		t.Errorf("on demand = %v", od)
	}
}
