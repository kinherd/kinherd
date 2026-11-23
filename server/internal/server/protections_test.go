// SPDX-License-Identifier: Apache-2.0

package server

import (
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

// A node that reports no owner protections (an older app) is never offered to other owners on the market; its own
// owner still uses it.
func TestMarketIgnoresNodesWithoutProtections(t *testing.T) {
	e := newMarketEnv(t, nil)
	bob, carol, dave := e.owner("bob"), e.owner("carol"), e.owner("dave")
	e.directNode("old-cheap", e.ownerKey("old-cheap", "node", carol), fakenode.Options{NoProtections: true})
	e.directNode("guarded", e.ownerKey("guarded", "node", dave), fakenode.Options{
		Protections: &protocol.Protections{RequireCharging: true, RequireIdle: true, IdleMinutes: 5, ScreenOff: true, MaxThermal: "moderate", Serving: true}})
	e.list("old-cheap", "stub-embed", 100, store.VisibilityMarket)
	e.list("guarded", "stub-embed", 9000, store.VisibilityMarket)
	_ = e.st.Grant(bob, credits.Unit, "g", "")
	key := e.ownerKey("bob-app", "client", bob)
	for i := 0; i < 3; i++ {
		if r, a := e.run(key, "X-Routing", "cheapest"); r.status != 200 || a.ServedBy != e.aliasOf("guarded") {
			t.Fatalf("bob: %d %s (served by %s)", r.status, r.body, a.ServedBy)
		}
	}
	if r, ra := e.route(key, `{"model":"stub-embed","preference":"cheapest"}`); r.status != 200 || len(ra.Candidates) != 1 || ra.Candidates[0].Price.Credits != 0.009 {
		t.Fatalf("route: %d %s", r.status, r.body)
	}
	// the public market counts only the protected listing
	if r := e.do("GET", "/public/v1/market", "", nil); r.status != 200 || !strings.Contains(string(r.body), `"listings":1`) {
		t.Fatalf("public market: %d %s", r.status, r.body)
	}
	// carol's own key still reaches her unprotected node (nothing leaves its owner)
	if r, a := e.run(e.ownerKey("carol-app", "client", carol)); r.status != 200 || a.ServedBy != "old-cheap" || a.Charged != 0 {
		t.Fatalf("carol: %d %s", r.status, r.body)
	}
	// the dashboard / admin view shows what each node reported
	for _, n := range e.srv.Nodes().Snapshot() {
		switch n.Name {
		case "old-cheap":
			if n.Protections != nil {
				t.Errorf("old-cheap protections %+v", n.Protections)
			}
		case "guarded":
			if n.Protections == nil || !n.Protections.ScreenOff || n.Protections.MaxThermal != "moderate" {
				t.Errorf("guarded protections %+v", n.Protections)
			}
		}
	}
}

// Only the unprotected node offers the model: other owners get model_not_found.
func TestMarketUnprotectedOnly(t *testing.T) {
	e := newMarketEnv(t, nil)
	bob, carol := e.owner("bob"), e.owner("carol")
	e.directNode("old", e.ownerKey("old", "node", carol), fakenode.Options{NoProtections: true})
	e.list("old", "stub-embed", 100, store.VisibilityMarket)
	_ = e.st.Grant(bob, credits.Unit, "g", "")
	if r, _ := e.run(e.ownerKey("bob-app", "client", bob)); r.status != 404 || errCode(t, r) != "model_not_found" {
		t.Fatalf("bob: %d %s", r.status, r.body)
	}
}

// A heartbeat's protections replace the hello's (the owner changed a rule, or the node paused).
func TestHeartbeatUpdatesProtections(t *testing.T) {
	e := newEnv(t, nil)
	out := make(chan any, 1)
	e.directNode("tv", "", fakenode.Options{Outbox: out})
	out <- protocol.Heartbeat{Type: protocol.TypeHeartbeat, Models: fakenode.DefaultModels(),
		Protections: &protocol.Protections{RequireCharging: true, Serving: false, Reason: strings.Repeat("x", 500)}}
	for i := 0; i < 300; i++ {
		for _, n := range e.srv.Nodes().Snapshot() {
			if n.Protections != nil && !n.Protections.Serving {
				if len(n.Protections.Reason) > 200 {
					t.Fatalf("reason not bounded: %d", len(n.Protections.Reason))
				}
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("heartbeat protections never applied")
}

// A node that reports serving false gets no jobs although it still lists its models; resuming makes it routable.
func TestPausedNodeIsNotRouted(t *testing.T) {
	e := newEnv(t, nil)
	out := make(chan any, 1)
	e.directNode("phone", "", fakenode.Options{Outbox: out,
		Protections: &protocol.Protections{RequireCharging: true, Serving: false, Reason: "on battery"}})
	key := e.key("app", "client", nil, 0)
	if e.srv.Nodes().Has("stub-embed") {
		t.Fatal("a paused node offers its model")
	}
	if r := e.do("POST", "/v1/models/stub-embed/run", key, jpegBytes(t)); r.status == 200 {
		t.Fatalf("a paused node served: %d %s", r.status, r.body)
	}
	// the owner page still knows its models and that it is paused
	var seen bool
	for _, n := range e.srv.Nodes().Snapshot() {
		seen = seen || (n.Name == "phone" && len(n.Models) > 0 && n.Protections != nil && !n.Protections.Serving)
	}
	if !seen {
		t.Fatal("paused node's models or protections not kept")
	}
	out <- protocol.Heartbeat{Type: protocol.TypeHeartbeat, Models: fakenode.DefaultModels(),
		Protections: &protocol.Protections{RequireCharging: true, Serving: true}}
	waitFor(t, "resume", func() bool { return e.srv.Nodes().Has("stub-embed") })
	if r := e.do("POST", "/v1/models/stub-embed/run", key, jpegBytes(t)); r.status != 200 {
		t.Fatalf("resumed node: %d %s", r.status, r.body)
	}
}

// A node paused by its owner protections keeps reporting its models (the account pages list and share them), but the
// hub routes nothing to it until it serves again.
func TestPausedNodeListedButNotRouted(t *testing.T) {
	e := newEnv(t, nil)
	out := make(chan any, 2)
	e.directNode("tv", "", fakenode.Options{Outbox: out})
	id := fakenode.DefaultModels()[0].ID
	if !e.srv.Nodes().Has(id) {
		t.Fatalf("serving node does not offer %s", id)
	}
	out <- protocol.Heartbeat{Type: protocol.TypeHeartbeat, Models: fakenode.DefaultModels(),
		Protections: &protocol.Protections{RequireCharging: true, Serving: false, Reason: "screen on"}}
	paused := false
	for i := 0; i < 300 && !paused; i++ {
		for _, n := range e.srv.Nodes().Snapshot() {
			if n.Name == "tv" && n.Protections != nil && !n.Protections.Serving {
				paused = true
				if len(n.Models) == 0 {
					t.Fatal("a paused node's models must stay listed")
				}
			}
		}
		if !paused {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if !paused {
		t.Fatal("heartbeat protections never applied")
	}
	if e.srv.Nodes().Has(id) {
		t.Fatal("a paused node must not be routed to")
	}
	for _, c := range e.srv.Nodes().Catalog() {
		if c.Model.ID == id {
			t.Fatalf("a paused node's model is in the routable catalog: %+v", c)
		}
	}
	out <- protocol.Heartbeat{Type: protocol.TypeHeartbeat, Models: fakenode.DefaultModels(),
		Protections: &protocol.Protections{RequireCharging: true, Serving: true}}
	for i := 0; i < 300; i++ {
		if e.srv.Nodes().Has(id) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("serving again, but still not routed to")
}
