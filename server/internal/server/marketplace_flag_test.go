// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"kinherd.dev/hub/server/internal/auth"
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

// flagFixture: home owns "home-tv" (private), carol owns "carol-tv" with an enabled market listing, bob owns no
// node and has credits. Both nodes offer direct connections on the client's subnet.
type flagFixture struct {
	e          *env
	bob, carol int64
}

func newFlagFixture(e *env) flagFixture {
	f := flagFixture{e: e, bob: e.owner("bob"), carol: e.owner("carol")}
	dir := func(ip string) fakenode.Options {
		return fakenode.Options{Direct: &protocol.Direct{Endpoints: []string{"https://" + ip + ":9443"}, CertSha256: certA,
			Subnets: []string{"192.168.100.0/24"}}}
	}
	e.directNode("home-tv", "", dir("192.168.100.2"))
	e.directNode("carol-tv", e.ownerKey("carol-tv", "node", f.carol), dir("192.168.100.3"))
	e.list("carol-tv", "stub-embed", 1000, store.VisibilityMarket)
	_ = e.st.Grant(f.bob, credits.Unit, "g", "")
	return f
}

func embedBody(t *testing.T) []byte {
	b, _ := json.Marshal(map[string]any{"model": "stub-embed", "input": []any{"data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(jpegBytes(t))}})
	return b
}

const routeBody = `{"model":"stub-embed","client":{"addresses":["192.168.100.50"]}}`

// cannotReachOthers checks that key reaches no node of another owner on any path: relay, /v1/route (relay and
// direct candidates), the OpenAI-compatible API and the model and node lists.
func (f flagFixture) cannotReachOthers(t *testing.T, key string) {
	t.Helper()
	e := f.e
	if r, _ := e.run(key); r.status != 404 || errCode(t, r) != "model_not_found" {
		t.Fatalf("relay reached another owner's node: %d %s", r.status, r.body)
	}
	if r, _ := e.route(key, routeBody); r.status != 404 || errCode(t, r) != "model_not_found" {
		t.Fatalf("route offered another owner's node: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/openai/v1/embeddings", key, embedBody(t)); r.status != 404 {
		t.Fatalf("openai reached another owner's node: %d %s", r.status, r.body)
	}
	if r := e.do("GET", "/openai/v1/models", key, nil); strings.Contains(string(r.body), "stub-embed") {
		t.Fatalf("openai models list another owner's model: %s", r.body)
	}
	if r := e.do("GET", "/v1/models", key, nil); strings.Contains(string(r.body), "stub-embed") {
		t.Fatalf("models list another owner's model: %s", r.body)
	}
	if r := e.do("GET", "/v1/nodes", key, nil); strings.Contains(string(r.body), "carol-tv") || strings.Contains(string(r.body), "home-tv") {
		t.Fatalf("nodes list another owner's node: %s", r.body)
	}
}

// servedOnlyBy checks that key's requests run (free) on node and that /v1/route offers nothing else.
func (f flagFixture) servedOnlyBy(t *testing.T, key, node string) {
	t.Helper()
	e := f.e
	for i := 0; i < 4; i++ {
		r, a := e.run(key)
		if r.status != 200 || a.ServedBy != node || a.Charged != 0 || !a.Price.Own {
			t.Fatalf("relay: want %s free, got %d %s", node, r.status, r.body)
		}
	}
	r, ra := e.route(key, routeBody)
	if r.status != 200 || len(ra.Candidates) == 0 {
		t.Fatalf("route: %d %s", r.status, r.body)
	}
	for _, c := range ra.Candidates {
		if c.Type == "direct" && c.Node != node {
			t.Fatalf("route offered %s: %s", c.Node, r.body)
		}
		if !c.Price.Own || c.Price.Credits != 0 {
			t.Fatalf("route priced: %s", r.body)
		}
	}
	if r := e.do("POST", "/openai/v1/embeddings", key, embedBody(t)); r.status != 200 {
		t.Fatalf("openai: %d %s", r.status, r.body)
	}
	if r := e.do("GET", "/v1/nodes", key, nil); !strings.Contains(string(r.body), node) {
		t.Fatalf("own node not listed: %s", r.body)
	}
}

// With the marketplace off (the default) no key reaches another owner's node, not even one that opted in, owners'
// own nodes keep working, and the market-only endpoints answer 403 market_disabled. Nothing is deleted.
func TestMarketplaceOffByDefault(t *testing.T) {
	e := newEnv(t, nil)
	if e.cfg.Market.Enabled {
		t.Fatal("the marketplace must be off by default")
	}
	f := newFlagFixture(e)
	f.cannotReachOthers(t, e.reachKey("bob-app", "client", f.bob, store.ReachMarket))
	f.cannotReachOthers(t, e.reachKey("bob-own", "client", f.bob, ""))
	f.servedOnlyBy(t, e.reachKey("carol-app", "client", f.carol, store.ReachMarket), "carol-tv")
	homeKey := e.key("home-app", "client", nil, 0)
	f.servedOnlyBy(t, homeKey, "home-tv")
	// The admin (operator) key is limited to the operator's own nodes too while the market is off (admin keys get
	// no direct tickets, so relay and OpenAI are checked; its node list stays a full management view).
	for i := 0; i < 6; i++ {
		if r, a := e.run(adminKey); r.status != 200 || a.ServedBy != "home-tv" {
			t.Fatalf("admin relay: want home-tv, got %d %s", r.status, r.body)
		}
	}
	if r := e.do("POST", "/openai/v1/embeddings", adminKey, embedBody(t)); r.status != 200 {
		t.Fatalf("admin openai: %d %s", r.status, r.body)
	}
	// and its offers (what relay, route and OpenAI pick from) contain only the operator's nodes.
	admin := &auth.Principal{Name: "admin", Kind: auth.KindAdmin, Scopes: []string{"*"}, Owner: store.HomeOwner, Routing: store.RoutingBalanced}
	os, _, _ := e.srv.offers(buyer{p: admin, pref: store.RoutingBalanced}, "stub-embed", e.srv.nodes.Candidates("stub-embed"))
	if len(os) == 0 {
		t.Fatal("admin has no offers")
	}
	for _, o := range os {
		if o.node != "home-tv" {
			t.Fatalf("admin offered %s with the market off", o.node)
		}
	}
	if r := e.do("GET", "/v1/nodes", adminKey, nil); !strings.Contains(string(r.body), "carol-tv") {
		t.Fatalf("admin management view should still list every node: %s", r.body)
	}
	if e.balance(f.bob) != credits.Unit || e.balance(f.carol) != 0 {
		t.Fatalf("balances moved: bob %s carol %s", e.balance(f.bob), e.balance(f.carol))
	}

	// Market endpoints.
	carolW := e.ownerKey("carol-writer", "client", f.carol, "*", ScopeListingsWrite)
	for _, c := range []struct{ path, key string }{{"/public/v1/market", ""}, {"/v1/earnings", carolW}, {"/v1/earnings", adminKey}} {
		r := e.do("GET", c.path, c.key, nil)
		if r.status != 403 || errCode(t, r) != "market_disabled" {
			t.Fatalf("%s: %d %s", c.path, r.status, r.body)
		}
	}
	// Own listings stay readable and editable, but are not offered.
	r := e.do("GET", "/v1/listings", carolW, nil)
	if r.status != 200 || !strings.Contains(string(r.body), `"marketEnabled":false`) || !strings.Contains(string(r.body), `"visibility":"market"`) {
		t.Fatalf("listings: %d %s", r.status, r.body)
	}
	if r := e.do("PUT", "/v1/listings", carolW, []byte(`{"node":"carol-tv","model":"stub-embed","price":0.002,"visibility":"market"}`)); r.status != 200 {
		t.Fatalf("edit listing: %d %s", r.status, r.body)
	}
	f.cannotReachOthers(t, e.reachKey("bob-app2", "client", f.bob, store.ReachMarket))
	// Wallet and spend stay (credits and the ledger are kept).
	for _, p := range []string{"/v1/wallet", "/v1/spend"} {
		if r := e.do("GET", p, carolW, nil); r.status != 200 {
			t.Fatalf("%s: %d %s", p, r.status, r.body)
		}
	}
	if r := e.do("GET", "/v1/admin/market", adminKey, nil); r.status != 200 || !strings.Contains(string(r.body), `"enabled":false`) {
		t.Fatalf("admin market: %d %s", r.status, r.body)
	}
	e.ledgerOK()
}

// With the marketplace on, a key reaches other owners' market listings only when its reach is "market"; the
// default reach is own nodes only, and the admin can switch a key's reach.
func TestMarketplaceKeyReach(t *testing.T) {
	e := newMarketEnv(t, nil)
	f := newFlagFixture(e)
	_, bobKey := e.adminKeyFor(f.bob, `{"name":"bob-app"}`) // default reach: own
	f.cannotReachOthers(t, bobKey)
	homeOwn := e.reachKey("home-own", "client", store.HomeOwner, store.ReachOwn)
	f.servedOnlyBy(t, homeOwn, "home-tv")
	if e.balance(f.bob) != credits.Unit {
		t.Fatalf("bob charged: %s", e.balance(f.bob))
	}
	if r := e.do("GET", "/public/v1/market", "", nil); r.status != 200 || !strings.Contains(string(r.body), `"model":"stub-embed"`) {
		t.Fatalf("public market: %d %s", r.status, r.body)
	}

	// Opting in restores the market behaviour: carol's listing serves bob, charged.
	var id int64
	ks, _ := e.st.ListKeys(false)
	for _, k := range ks {
		if k.Name == "bob-app" {
			id = k.ID
			if k.Reach != store.ReachOwn {
				t.Fatalf("default reach %q", k.Reach)
			}
		}
	}
	if r := e.do("PATCH", fmt.Sprintf("/v1/admin/keys/%d", id), adminKey, []byte(`{"reach":"everyone"}`)); r.status != 400 {
		t.Fatalf("bad reach accepted: %d %s", r.status, r.body)
	}
	if r := e.do("PATCH", fmt.Sprintf("/v1/admin/keys/%d", id), adminKey, []byte(`{"reach":"market"}`)); r.status != 200 ||
		!strings.Contains(string(r.body), `"reach":"market"`) {
		t.Fatalf("patch reach: %d %s", r.status, r.body)
	}
	r, a := e.run(bobKey)
	if r.status != 200 || a.ServedBy != e.aliasOf("carol-tv") || a.Charged != 0.001 {
		t.Fatalf("market relay: %d %s", r.status, r.body)
	}
	r, ra := e.route(bobKey, routeBody)
	if r.status != 200 || len(ra.Candidates) == 0 {
		t.Fatalf("market route: %d %s", r.status, r.body)
	}
	for _, c := range ra.Candidates {
		if c.Type == "direct" && c.Node != "carol-tv" {
			t.Fatalf("route offered %s: %s", c.Node, r.body)
		}
	}
	if r := e.do("POST", "/openai/v1/embeddings", bobKey, embedBody(t)); r.status != 200 {
		t.Fatalf("market openai: %d %s", r.status, r.body)
	}
	if r := e.do("GET", "/v1/nodes", bobKey, nil); !strings.Contains(string(r.body), e.aliasOf("carol-tv")) || strings.Contains(string(r.body), "carol") ||
		strings.Contains(string(r.body), "home-tv") {
		t.Fatalf("market nodes: %s", r.body)
	}
	e.ledgerOK()
}
