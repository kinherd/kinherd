// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"context"
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

// stopDuringRun starts a run on a node that takes latency, stops the hub with grace while it runs, and returns the
// client's answer, how long the stop took and the audit status of the run once the store is closed.
func stopDuringRun(t *testing.T, latency, grace time.Duration) (r resp, took time.Duration, audited int) {
	t.Helper()
	e := newEnv(t, nil)
	e.node("tv", fakenode.Options{Latency: latency})
	key, img := e.key("mac", store.KindClient, nil, 0), jpegBytes(t)
	answer := make(chan resp, 1)
	go func() { answer <- e.do("POST", "/v1/models/stub-embed/run", key, img, "Content-Type", "image/jpeg") }()
	waitFor(t, "the run", func() bool { return e.srv.Nodes().Snapshot()[0].InFlight == 1 })
	start := time.Now()
	e.srv.Stop(grace, e.ts.Config)
	took = time.Since(start)
	// Everything is recorded when Stop returns: what follows is only what the audit queue already holds.
	e.st.Flush()
	es, _, err := e.st.AuditPage(1, 0, "", "stub-embed")
	if err != nil || len(es) != 1 {
		t.Fatalf("the run has no audit entry after the stop: %v %v", es, err)
	}
	return <-answer, took, es[0].Status
}

func TestStopFinishesRunningRequests(t *testing.T) {
	r, took, audited := stopDuringRun(t, 1200*time.Millisecond, 20*time.Second)
	if r.status != 200 || audited != 200 {
		t.Errorf("the client got %d, the audit says %d; want 200: %s", r.status, audited, r.body)
	}
	if took > 10*time.Second {
		t.Errorf("the stop took %v, longer than the request needs", took)
	}
}

func TestStopEndsRequestsAfterTheGrace(t *testing.T) {
	r, took, audited := stopDuringRun(t, 20*time.Second, 300*time.Millisecond)
	if r.status != 503 || audited != 503 {
		t.Errorf("the client got %d, the audit says %d; want 503", r.status, audited)
	}
	if took > 300*time.Millisecond+stopWait+time.Second {
		t.Errorf("the stop took %v", took)
	}
}

// A node that never reads does not hold the stop up for longer than stopWait, and its session is over by then.
func TestStopWithSilentNode(t *testing.T) {
	e := newEnv(t, nil)
	h := map[string][]string{"Authorization": {"Bearer " + e.key("silent", store.KindNode, nil, 0)}}
	c, _, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(e.ts.URL, "http")+"/v1/nodes/connect", &websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	start := time.Now()
	e.srv.Stop(20*time.Second, e.ts.Config)
	if took := time.Since(start); took > stopWait+time.Second {
		t.Errorf("the stop took %v", took)
	}
	if !e.srv.nodes.WaitSessions(0) {
		t.Error("the session outlived the stop")
	}
}

// The close reaches every node before the stop cuts the connections, so a node reads why.
func TestStopTellsTheNodes(t *testing.T) {
	e := newEnv(t, nil)
	codes := make(chan websocket.StatusCode, 20)
	for i := range cap(codes) {
		h := map[string][]string{"Authorization": {"Bearer " + e.key("n"+strconv.Itoa(i), store.KindNode, nil, 0)}}
		c, _, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(e.ts.URL, "http")+"/v1/nodes/connect", &websocket.DialOptions{HTTPHeader: h})
		if err != nil {
			t.Fatal(err)
		}
		defer c.CloseNow()
		go func() {
			_, _, err := c.Read(context.Background())
			codes <- websocket.CloseStatus(err)
		}()
	}
	e.srv.Stop(20*time.Second, e.ts.Config)
	for range cap(codes) {
		if c := <-codes; c != protocol.CloseHubStops {
			t.Errorf("close code %d, want %d", c, protocol.CloseHubStops)
		}
	}
}

// A clean-up that fails is reported, each part of it.
func TestPruneReportsErrors(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.Audit.UsageDays, c.Audit.AccountEventsDays = 396, 365 })
	e.srv.Drain()
	e.st.Close()
	var buf bytes.Buffer
	defer slog.SetDefault(slog.Default())
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	e.srv.pruneOld(time.Now())
	for _, want := range []string{"audit not pruned", "daily usage not pruned", "account events not pruned", "old sign-ins and codes not pruned"} {
		if !strings.Contains(buf.String(), `"`+want+`"`) {
			t.Errorf("no %q in the log:\n%s", want, buf.String())
		}
	}
}
