// SPDX-License-Identifier: Apache-2.0

package node

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"kinherd.dev/hub/node-linux/internal/guest"
	"kinherd.dev/hub/node-linux/internal/hub"
	"kinherd.dev/hub/node-linux/internal/llm"
	"kinherd.dev/hub/node-linux/internal/trust"
)

// chatServer is an OpenAI-compatible server whose health check answers with *health.
func chatServer(t *testing.T, health *atomic.Int32) string {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(int(health.Load()))
			return
		}
		_, _ = io.WriteString(w, `{"id":"c1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(s.Close)
	return s.URL
}

// addChat gives n the chat model id behind url.
func addChat(n *Node, id, url string) {
	l := llm.New(llm.Config{ID: id, URL: url}, n.Log)
	l.LoadPoll = 10 * time.Millisecond
	n.llms = append(n.llms, l)
}

// said is a hello or heartbeat in short: whether the node serves, why not, and its models with their states.
func said(m map[string]any) string {
	p, _ := m["protections"].(map[string]any)
	out := fmt.Sprint(p["serving"])
	if why, _ := p["reason"].(string); why != "" {
		out += " (" + why + ")"
	}
	models, _ := m["models"].([]any)
	for _, x := range models {
		mo := x.(map[string]any)
		out += fmt.Sprint(" ", mo["id"], ":", mo["state"])
	}
	return out
}

// until reads frames until the node says want; no frame on the way may satisfy never.
func (h *linkHub) until(want string, never func(string) bool) {
	h.t.Helper()
	var last string
	late := time.After(10 * time.Second)
	for last != want {
		select {
		case m := <-h.frames:
			if m["type"] != "hello" && m["type"] != "heartbeat" {
				continue
			}
			if last = said(m); never != nil && never(last) {
				h.t.Fatalf("on the way to %q the node said %q", want, last)
			}
		case <-late:
			h.t.Fatalf("the node said last %q, want %q", last, want)
		}
	}
}

var inUse = guest.Decision{Reason: "user active; serving after 10m0s idle"}

// waitingNode serves the package pkg-c if tflite, the chat models chat and broken, on a hub with these further fields
// in its welcome. Only the test changes what the policy says.
func waitingNode(t *testing.T, welcome string, tflite bool) (*linkHub, *Node, *atomic.Int32, *websocket.Conn) {
	h := newLinkHub(t, false)
	h.extra = welcome
	n := servingNode(t, h)
	n.Settings.Policy.CheckSeconds = 3600
	fakeModels(t)
	delete(n.slots, "pkg-a")
	if !tflite {
		delete(n.slots, "pkg-c")
	}
	health, bad := new(atomic.Int32), new(atomic.Int32)
	health.Store(200)
	bad.Store(500)
	addChat(n, "chat", chatServer(t, health))
	addChat(n, "broken", chatServer(t, bad))
	serve(t, n)
	return h, n, health, <-h.conns
}

// pause makes n wait until its chat model is off and the loop in Serve saw that: the policy never goes back sooner.
func pause(t *testing.T, n *Node) {
	t.Helper()
	n.SetDecision(inUse)
	wait(t, "the chat model is off", func() bool {
		var st Status
		b, _ := os.ReadFile(filepath.Join(n.Paths.State, "status.json"))
		return json.Unmarshal(b, &st) == nil && !st.Policy.Serving && st.LLM[0].State == llm.StateUnloaded
	})
}

// A computer that is in use keeps its models on the hub's pages, without serving them, and serves them again afterwards.
func TestWaitingNodeReportsItsModels(t *testing.T) {
	h, n, _, c := waitingNode(t, `,"routesOnServing":true`, true)
	h.until("true pkg-c:loaded chat:loaded", nil)

	pause(t, n)
	h.until("false (user active; serving after 10m0s idle) pkg-c:loaded chat:unloaded", func(s string) bool { return !strings.Contains(s, "chat:") })
	h.send(c, job("late"))
	if m := h.next("result", func(m map[string]any) bool { return m["id"] == "late" }); m["status"] != 503.0 {
		t.Errorf("a run while the computer is in use: %v", m)
	}

	n.SetDecision(guest.Decision{Serving: true, Reason: "serving"})
	h.until("true pkg-c:loaded chat:loaded", nil)
	h.send(c, job("again"))
	if m := h.next("result", func(m map[string]any) bool { return m["id"] == "again" }); m["status"] != 200.0 {
		t.Errorf("a run afterwards: %v", m)
	}

	n.finishJobs()
	h.until("false (stopping once the running jobs are done)", nil)
}

// While the only model loads after the wait, it stays listed and the node does not serve yet.
func TestWaitingNodeLoadsItsModel(t *testing.T) {
	h, n, health, _ := waitingNode(t, `,"routesOnServing":true`, false)
	h.until("true chat:loaded", nil)
	pause(t, n)
	h.until("false (user active; serving after 10m0s idle) chat:unloaded", nil)

	health.Store(503) // llama-server answers so while it loads
	n.SetDecision(guest.Decision{Serving: true, Reason: "serving"})
	gone := func(s string) bool {
		return !strings.Contains(s, "chat:") || strings.HasPrefix(s, "true") && !strings.Contains(s, "chat:loaded")
	}
	h.next("heartbeat", func(m map[string]any) bool {
		s := said(m)
		if gone(s) {
			t.Errorf("while the model loads the node says %q", s)
		}
		return strings.HasPrefix(s, "false (starting: the chat model loads) chat:")
	})
	if st := n.Status(); !st.Loading || !st.Policy.Serving {
		t.Errorf("status while the model loads: loading %v, policy %+v", st.Loading, st.Policy)
	}
	health.Store(200)
	h.until("true chat:loaded", gone)
	if n.Status().Loading {
		t.Error("status: still loading once the model answers")
	}

	pause(t, n)
	h.until("false (user active; serving after 10m0s idle) chat:unloaded", nil)
	health.Store(500) // broken from now on
	n.SetDecision(guest.Decision{Serving: true, Reason: "serving"})
	h.until("true", nil)
	pause(t, n)
	h.until("false (user active; serving after 10m0s idle)", nil)
}

// A hub that does not say "routesOnServing" would send jobs to any node with a model: it hears of none while the node waits.
func TestWaitingNodeTellsAnOlderHubNoModels(t *testing.T) {
	h, n, _, _ := waitingNode(t, "", true)
	h.until("true pkg-c:loaded chat:loaded", nil)
	listed := func(s string) bool {
		return strings.HasPrefix(s, "false") && strings.Contains(s, ":") && !strings.Contains(s, "starting")
	}
	pause(t, n)
	h.until("false (user active; serving after 10m0s idle)", listed)
	n.SetDecision(guest.Decision{Serving: true, Reason: "serving"})
	h.until("true pkg-c:loaded chat:loaded", listed)
}

// The hello comes before the hub says what it is, so it has no models of a waiting node; they follow after the welcome.
func TestWaitingNodeConnects(t *testing.T) {
	h, n, _, c := waitingNode(t, `,"routesOnServing":true`, true)
	h.until("true pkg-c:loaded chat:loaded", nil)
	pause(t, n)
	h.until("false (user active; serving after 10m0s idle) pkg-c:loaded chat:unloaded", nil)
	c.CloseNow()
	if m := h.next("hello", func(m map[string]any) bool { return m["type"] == "hello" }); said(m) != "false (user active; serving after 10m0s idle)" {
		t.Errorf("hello: %s", said(m))
	}
	h.until("false (user active; serving after 10m0s idle) pkg-c:loaded chat:unloaded", nil)
}

// A revoked chat model and one that a package replaces stay out while the node waits.
func TestWaitingNodeLeavesOutWhatItMayNotServe(t *testing.T) {
	n := testNode(t)
	addChat(n, "chat", "http://127.0.0.1:1")
	n.SetDecision(inUse)
	if ms := n.Models(false); len(ms) != 1 || ms[0].State != llm.StateUnloaded || ms[0].Backend != nil || !ms[0].Local {
		t.Errorf("models %+v", ms)
	}
	if ms := n.Models(true); len(ms) != 0 {
		t.Errorf("models that answer now: %+v", ms)
	}
	n.rev.list = &trust.RevList{Packages: []trust.RevPackage{{ID: "chat", Version: trust.RevAny}}}
	if ms := n.Models(false); len(ms) != 0 {
		t.Errorf("revoked: %+v", ms)
	}
	n.rev.list = nil
	n.slots["chat"] = &slot{state: "error"}
	if ms := n.Models(false); len(ms) != 0 {
		t.Errorf("beside a package of its id: %+v", ms)
	}
}

// The status of the computer says what it waits for in the words of the hub's pages, and the policy's reason.
func TestStatusSaysWhatItWaitsFor(t *testing.T) {
	n := testNode(t)
	for reason, want := range map[string]string{
		"user active; serving after 10m0s idle":                          "waiting until nobody uses this computer (user active; serving after 10m0s idle)",
		"waiting for the machine to stay idle; serving after 10m0s idle": "waiting until nobody uses this computer (waiting for",
		"on battery; CPU busy (40 % by other processes)":                 "waiting until it is plugged in and other programs leave it idle (on battery; CPU busy",
		"on battery; hot (95 °C)":                                        "waiting until it is plugged in and it has cooled down (",
		"starting":                                                       "starting",
	} {
		n.SetDecision(guest.Decision{Reason: reason})
		if got := n.Status().Policy.Reason; !strings.HasPrefix(got, want) {
			t.Errorf("%q: %q", reason, got)
		}
		if got := n.protections(); got.Serving || got.Reason != reason {
			t.Errorf("the hub hears %+v", got)
		}
	}
	n.SetDecision(guest.Decision{Serving: true, Reason: "serving"})
	if got := n.Status().Policy.Reason; got != "serving" {
		t.Errorf("serving: %q", got)
	}
}

var _ hub.Backend = (*Node)(nil)
