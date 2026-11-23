// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

func nodesOf(ks []keyBundle) []string {
	out := []string{}
	for _, k := range ks {
		out = append(out, k.Node)
	}
	return out
}

// Routing in credits mode: the buyer's own devices first and free, then other owners' shared-for-credits devices
// with their table prices; unlisted, frozen, capped and unaffordable devices are not offered.
func TestCreditsRoutingTiers(t *testing.T) {
	e, l := marketCreditsEnv(t, nil)
	bob, carol, dan := e.owner("bob"), e.owner("carol"), e.owner("dan")
	bobKey := e.ownerKey("bob-app", "client", bob)
	e.sealedNode(carol, "carol.tv", fakenode.Options{})
	_, danKeyID := e.sealedNode(dan, "dan.pi", fakenode.Options{})

	// Nothing shared yet, nothing of bob's own: the model is not available to bob at all.
	if st, _, r := e.sealingKeys(bobKey, "stub-embed"); st != 404 || errCode(t, r) != "model_not_found" {
		t.Fatalf("nothing shared: %d %s", st, r.body)
	}
	e.share("carol.tv", "stub-embed")
	e.share("dan.pi", "stub-embed")
	// Shared, but bob has no credits: 402 naming the own-device fallback.
	st, _, r := e.sealingKeys(bobKey, "stub-embed")
	if st != 402 || errCode(t, r) != "insufficient_credits" ||
		!strings.Contains(string(r.body), "stub-embed costs 1 credits per request (size S) on the cheapest shared device and you have 0 available; your own devices run stub-embed for free") {
		t.Fatalf("broke: %d %s", st, r.body)
	}
	e.grant(bob, "5")
	st, ks, r := e.sealingKeys(bobKey, "stub-embed")
	if st != 200 || len(ks) != 2 || ks[0].Price["credits"] == nil {
		t.Fatalf("priced keys: %d %s", st, r.body)
	}
	if p := ks[0].Price["credits"].(map[string]any); p["S"] != 1.0 || p["M"] != 4.0 || p["L"] != 16.0 {
		t.Fatalf("prices %v", p)
	}
	// bob's own device comes first and is free.
	e.sealedNode(bob, "bob.mac", fakenode.Options{})
	st, ks, r = e.sealingKeys(bobKey, "stub-embed")
	if st != 200 || len(ks) != 3 || ks[0].Node != "bob.mac" || ks[0].Price["own"] != true || ks[1].Price["credits"] == nil || ks[2].Price["credits"] == nil {
		t.Fatalf("own first: %d %s", st, r.body)
	}
	// A frozen node, or every node of a frozen owner, leaves the priced tier; so does a seller at an earn cap.
	l.mu.Lock()
	l.frozen[[2]int64{dan, danKeyID}] = true
	l.mu.Unlock()
	if _, ks, _ = e.sealingKeys(bobKey, "stub-embed"); strings.Join(nodesOf(ks), ",") != "bob.mac,carol.tv" {
		t.Fatalf("frozen node offered: %v", nodesOf(ks))
	}
	l.mu.Lock()
	l.capped[carol] = true
	l.mu.Unlock()
	if _, ks, _ = e.sealingKeys(bobKey, "stub-embed"); strings.Join(nodesOf(ks), ",") != "bob.mac" {
		t.Fatalf("capped seller offered: %v", nodesOf(ks))
	}
	// The frozen node's owner still uses it (own devices are never refused for credits).
	danKey := e.ownerKey("dan-app", "client", dan)
	if _, ks, _ = e.sealingKeys(danKey, "stub-embed"); len(ks) != 1 || ks[0].Node != "dan.pi" || ks[0].Price["own"] != true {
		t.Fatalf("owner of a frozen node: %v", nodesOf(ks))
	}
	l.mu.Lock()
	l.frozen, l.capped = map[[2]int64]bool{}, map[int64]bool{}
	l.mu.Unlock()
	// A key of reach "own" sees only bob's devices; the admin key never buys either.
	ownKey := e.reachKey("bob-own", "client", bob, store.ReachOwn)
	if _, ks, _ = e.sealingKeys(ownKey, "stub-embed"); strings.Join(nodesOf(ks), ",") != "bob.mac" {
		t.Fatalf("reach own: %v", nodesOf(ks))
	}
	// A paused listing is not offered; an unlisted (private) one neither.
	if _, err := e.st.UpsertListing(store.Listing{Owner: dan, Node: "dan.pi", Model: "stub-embed", Enabled: false, Visibility: store.VisibilityMarket}); err != nil {
		t.Fatal(err)
	}
	if _, ks, _ = e.sealingKeys(bobKey, "stub-embed"); strings.Join(nodesOf(ks), ",") != "bob.mac,carol.tv" {
		t.Fatalf("paused listing offered: %v", nodesOf(ks))
	}
	// A node without owner protections is never offered to other owners.
	e.sealedNode(dan, "dan.old", fakenode.Options{NoProtections: true})
	e.share("dan.old", "stub-embed")
	if _, ks, _ = e.sealingKeys(bobKey, "stub-embed"); strings.Contains(strings.Join(nodesOf(ks), ","), "dan.old") {
		t.Fatalf("unprotected node offered: %v", nodesOf(ks))
	}
	// X-Max-Price below the table price: only the free tier is left.
	if r := e.do("GET", "/v1/sealing/keys?model=stub-embed", bobKey, nil, "X-Max-Price", "0.5"); !strings.Contains(string(r.body), "bob.mac") || strings.Contains(string(r.body), "carol.tv") {
		t.Fatalf("max price: %s", r.body)
	}
	e.creditsOK()
}

// Sharing for credits needs a table price; listing prices are ignored in credits mode.
func TestCreditsListingsNeedTablePrice(t *testing.T) {
	e, _ := marketCreditsEnv(t, nil)
	carol := e.owner("carol")
	e.sealedNode(carol, "carol.tv", fakenode.Options{Models: []protocol.Model{
		{ID: "stub-embed", Version: "1", Task: "image-embedding", Backend: "stub-cpu", State: "loaded"},
		{ID: "unpriced", Version: "1", Task: "image-embedding", Backend: "stub-cpu", State: "loaded"},
	}})
	carolKey := e.ownerKey("carol-app", "client", carol, ScopeListingsWrite)
	r := e.do("PUT", "/v1/listings", carolKey, []byte(`{"node":"carol.tv","model":"unpriced","visibility":"market"}`))
	if r.status != 400 || !strings.Contains(string(r.body), "has no price in this hub's price table") {
		t.Fatalf("unpriced: %d %s", r.status, r.body)
	}
	r = e.do("PUT", "/v1/listings", carolKey, []byte(`{"node":"carol.tv","model":"stub-embed","visibility":"market","price":50,"pricePerSecond":3}`))
	var out struct {
		Listings []store.Listing `json:"listings"`
	}
	if r.status != 200 || json.Unmarshal(r.body, &out) != nil || len(out.Listings) != 1 || out.Listings[0].Price != 0 || out.Listings[0].PerSecond != 0 {
		t.Fatalf("priced listing: %d %s", r.status, r.body)
	}
	// Private stays possible for any model.
	if r := e.do("PUT", "/v1/listings", carolKey, []byte(`{"node":"carol.tv","model":"unpriced","visibility":"private"}`)); r.status != 200 {
		t.Fatalf("private: %d %s", r.status, r.body)
	}
}

// A sealed run on another owner's device: the table price of the envelope's size class is held before dispatch,
// settled on a sealed 2xx answer, and released on anything else; a reused request id is never charged twice.
func TestCreditsSealedRunHoldAndNetwork(t *testing.T) {
	e, l := marketCreditsEnv(t, nil)
	bob, carol := e.owner("bob"), e.owner("carol")
	bobKey := e.ownerKey("bob-app", "client", bob)
	job, carolKeyID := e.sealedNode(carol, "carol.tv", fakenode.Options{})
	e.share("carol.tv", "stub-embed")
	e.grant(bob, "30")

	// S: 1 credit is held, and offered for settlement with the facts of the run.
	r, a := e.sealedRunTo(bobKey, "stub-embed", "carol.tv", job, 1000, "X-Request-ID", "bob-0001")
	if r.status != 200 || a["charged"] != 1.0 || a["servedBy"] != e.aliasOf("carol.tv") {
		t.Fatalf("S run: %d %s", r.status, r.body)
	}
	if p := a["price"].(map[string]any); p["credits"] != 1.0 || p["sizeClass"] != "S" || p["priceVersion"] != "t1" {
		t.Fatalf("price %v", p)
	}
	h := l.holds[0]
	if h.SizeClass != credits.SizeS || h.PriceVersion != "t1" || h.NodeKey != carolKeyID || h.Seller != carol || h.Amount != credits.Unit ||
		h.Ref != fmt.Sprintf("r:%d:bob-0001", keyIDOf(t, e, "bob-app")) || h.Source != store.HoldRelay || h.KeyName != "" {
		t.Fatalf("hold %+v", h)
	}
	// The ledger never records key names (docs/CREDITS.md): the stored hold has none.
	if sh, err := e.st.HoldByRef(h.Ref); err != nil || sh.KeyName != "" {
		t.Fatalf("stored hold key name %q (%v)", sh.KeyName, err)
	}
	st := l.settles[0]
	if st.Seller != carol || st.NodeKey != carolKeyID || st.Node != "carol.tv" || st.Price != credits.Unit || st.SameNetwork || st.SellerSince.IsZero() {
		t.Fatalf("settlement %+v", st)
	}
	if e.balance(bob) != 29*credits.Unit {
		t.Fatalf("balance after one S run: %s", e.balance(bob))
	}
}

// A priced device on the buyer's own network would earn nothing: it is not offered and a sealed request to it is
// refused before it runs (nothing held, the device does no work). A network change during the run still releases
// at settlement (same_network), and that release is counted.
func TestCreditsSameNetworkNotOffered(t *testing.T) {
	e, l := marketCreditsEnv(t, nil)
	bob, carol := e.owner("bob"), e.owner("carol")
	bobKey := e.ownerKey("bob-app", "client", bob)
	var seen int32
	job, _ := e.sealedNode(carol, "carol.tv", fakenode.Options{Seen: func(protocol.Run) { atomic.AddInt32(&seen, 1) }})
	e.share("carol.tv", "stub-embed")
	e.grant(bob, "30")
	l.mu.Lock()
	l.sameNet = e.srv.realSameNetwork // the tests' client and node both connect from loopback: one network
	l.mu.Unlock()
	if _, ks, r := e.sealingKeys(bobKey, "stub-embed"); len(ks) != 0 {
		t.Fatalf("a device on the buyer's network is offered: %s", r.body)
	}
	r, _ := e.sealedRunTo(bobKey, "stub-embed", "carol.tv", job, 1000, "X-Request-ID", "bob-net-1")
	if r.status != 409 {
		t.Fatalf("sealed run on the buyer's network: %d %s", r.status, r.body)
	}
	if h, _, _ := l.counts(); h != 0 || atomic.LoadInt32(&seen) != 0 {
		t.Fatalf("held %d, device ran %d", h, seen)
	}
	// The network changes once the hold is placed (the request already passed the checks): released, counted.
	l.mu.Lock()
	l.sameNet = func(string, string) bool { l.mu.Lock(); defer l.mu.Unlock(); return len(l.holds) > 0 }
	l.mu.Unlock()
	r, _ = e.sealedRunTo(bobKey, "stub-embed", "carol.tv", job, 1000, "X-Request-ID", "bob-net-2")
	if r.status != 200 || len(l.releases) != 1 || l.releases[0] != credits.ReleaseSameNetwork || e.balance(bob) != 30*credits.Unit {
		t.Fatalf("mid-request change: %d %v %s", r.status, l.releases, e.balance(bob))
	}
	if m := e.do("GET", "/metrics", adminKey, nil); !strings.Contains(string(m.body), `aigateway_credits_served_released_total{reason="same_network"} 1`) {
		t.Fatalf("release not counted: %s", m.body)
	}
}

// keyIDOf is the id of the key named name.
func keyIDOf(t *testing.T, e *env, name string) int64 {
	t.Helper()
	ks, err := e.st.ListKeys(false)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range ks {
		if k.Name == name {
			return k.ID
		}
	}
	t.Fatalf("no key %s", name)
	return 0
}

func TestCreditsChargesBySizeClass(t *testing.T) {
	e, _ := marketCreditsEnv(t, nil)
	bob, carol := e.owner("bob"), e.owner("carol")
	bobKey := e.ownerKey("bob-app", "client", bob)
	job, _ := e.sealedNode(carol, "carol.tv", fakenode.Options{Models: []protocol.Model{
		{ID: "stub-embed", Version: "1", Task: "image-embedding", Backend: "stub-cpu", State: "loaded"},
		{ID: "big", Version: "1", Task: "image-embedding", Backend: "stub-cpu", State: "loaded"},
	}})
	e.share("carol.tv", "stub-embed")
	e.share("carol.tv", "big")
	e.grant(bob, "200")
	want := credits.Micro(200 * credits.Unit)
	for i, tc := range []struct {
		model string
		n     int
		class credits.SizeClass
		price credits.Micro
	}{
		{"stub-embed", 100, credits.SizeS, 1},
		{"stub-embed", envelopeOver(credits.SmallMax), credits.SizeM, 4},
		{"stub-embed", envelopeOver(credits.MediumMax), credits.SizeL, 16},
		{"big", 100, credits.SizeS, 10},
		{"big", envelopeOver(credits.MediumMax), credits.SizeL, 100}, // 160, capped at maxPrice
	} {
		r, a := e.sealedRunTo(bobKey, tc.model, "carol.tv", job, tc.n)
		if r.status != 200 || a["charged"] != float64(tc.price) || a["price"].(map[string]any)["sizeClass"] != string(tc.class) {
			t.Fatalf("%d %s %s: %d %s", i, tc.model, tc.class, r.status, r.body)
		}
		want -= tc.price * credits.Unit
		if e.balance(bob) != want {
			t.Fatalf("%d: bob %s, want %s", i, e.balance(bob), want)
		}
		e.creditsOK()
	}
	// 131 credits spent: carol earned floor(price × 0.85) of each, the platform the rest; the sums match.
	plat, _ := e.st.PlatformBalance()
	if e.balance(carol)+plat != 131*credits.Unit || plat != credits.Micro(131*credits.Unit).MulDiv(1500, 10000) {
		t.Fatalf("carol %s platform %s", e.balance(carol), plat)
	}
}

// Failures release the hold in full: a node error, an answer that is not sealed, a lost settlement; a reused
// X-Request-ID is refused while its hold was charged; an unaffordable run is 402 before anything is forwarded.
func TestCreditsReleaseAndReplay(t *testing.T) {
	e, l := marketCreditsEnv(t, nil)
	bob, carol := e.owner("bob"), e.owner("carol")
	bobKey := e.ownerKey("bob-app", "client", bob)
	var mu sync.Mutex
	runs := 0
	job, _ := e.sealedNode(carol, "carol.tv", fakenode.Options{Seen: func(protocol.Run) { mu.Lock(); runs++; mu.Unlock() }})
	e.share("carol.tv", "stub-embed")

	// No credits: 402 with the own-device fallback, and the node never saw the request.
	r, _ := e.sealedRunTo(bobKey, "stub-embed", "carol.tv", job, 100)
	if r.status != 402 || errCode(t, r) != "insufficient_credits" || !strings.Contains(string(r.body), "your own devices run stub-embed for free") {
		t.Fatalf("broke: %d %s", r.status, r.body)
	}
	mu.Lock()
	if runs != 0 {
		t.Fatal("an unpaid request reached the node")
	}
	mu.Unlock()
	e.grant(bob, "3")
	// M costs 4: more than bob has.
	if r, _ := e.sealedRunTo(bobKey, "stub-embed", "carol.tv", job, envelopeOver(credits.SmallMax)); r.status != 402 ||
		!strings.Contains(string(r.body), "costs 4 credits per request (size M)") {
		t.Fatalf("M unaffordable: %d %s", r.status, r.body)
	}
	// Served once; the same request id again is refused and charged once.
	if r, a := e.sealedRunTo(bobKey, "stub-embed", "carol.tv", job, 100, "X-Request-ID", "bob-0001"); r.status != 200 || a["charged"] != 1.0 {
		t.Fatalf("run: %d %s", r.status, r.body)
	}
	if r, _ := e.sealedRunTo(bobKey, "stub-embed", "carol.tv", job, 100, "X-Request-ID", "bob-0001"); r.status != 409 || errCode(t, r) != "duplicate_request" {
		t.Fatalf("replayed id: %d %s", r.status, r.body)
	}
	if e.balance(bob) != 2*credits.Unit {
		t.Fatalf("charged twice: %s", e.balance(bob))
	}
	// The ledger cannot settle (not built yet, or the database): the hold goes back, the answer is withheld.
	l.mu.Lock()
	l.failNext = store.ErrNotBuilt
	l.mu.Unlock()
	if r, _ := e.sealedRunTo(bobKey, "stub-embed", "carol.tv", job, 100, "X-Request-ID", "bob-0002"); r.status != 503 || errCode(t, r) != "unavailable" {
		t.Fatalf("settle failed: %d %s", r.status, r.body)
	}
	if e.balance(bob) != 2*credits.Unit {
		t.Fatalf("charged without a settlement: %s", e.balance(bob))
	}
	// After a refund the same request id runs again, as a new attempt (#2).
	if r, a := e.sealedRunTo(bobKey, "stub-embed", "carol.tv", job, 100, "X-Request-ID", "bob-0002"); r.status != 200 || a["charged"] != 1.0 {
		t.Fatalf("retry after refund: %d %s", r.status, r.body)
	}
	if last := l.holds[len(l.holds)-1]; !strings.HasSuffix(last.Ref, ":bob-0002#2") {
		t.Fatalf("retry ref %s", last.Ref)
	}
	e.creditsOK()

	// A node that answers an error, or 200 without a sealed answer, is not paid.
	dan := e.owner("dan")
	job2, _ := e.sealedNode(dan, "dan.err", fakenode.Options{Handle: failingHandler(500, `{"error":{"code":"inference_failed","message":"x"}}`)})
	job3, _ := e.sealedNode(dan, "dan.liar", fakenode.Options{Handle: failingHandler(200, `{"output":{"embedding":[1,2]}}`)})
	e.share("dan.err", "stub-embed")
	e.share("dan.liar", "stub-embed")
	before := e.balance(bob)
	_, _, rel := l.counts()
	if r, _ := e.sealedRunTo(bobKey, "stub-embed", "dan.err", job2, 100); r.status != 500 {
		t.Fatalf("node error: %d %s", r.status, r.body)
	}
	if r, a := e.sealedRunTo(bobKey, "stub-embed", "dan.liar", job3, 100); r.status != 200 || a["charged"] != 0.0 {
		t.Fatalf("unsealed answer: %d %s", r.status, r.body)
	}
	if _, _, rel2 := l.counts(); rel2 != rel+2 || e.balance(bob) != before {
		t.Fatalf("not released: %d → %d, bob %s → %s", rel, rel2, before, e.balance(bob))
	}
	for _, reason := range l.releases {
		if reason != credits.ReleaseNotServed {
			t.Fatalf("release reason %s", reason)
		}
	}
	// Every hold ended: none is still held.
	if hs, _ := e.st.OpenHolds(bob, 100); len(hs) != 0 {
		t.Fatalf("open holds %+v", hs)
	}
	e.creditsOK()
}

// A seller at an earn cap at settlement time (the cap was reached while the request ran) is released: the
// buyer pays nothing.
func TestCreditsEarnCapAtSettlement(t *testing.T) {
	e, l := marketCreditsEnv(t, nil)
	bob, carol := e.owner("bob"), e.owner("carol")
	bobKey := e.ownerKey("bob-app", "client", bob)
	job, _ := e.sealedNode(carol, "carol.tv", fakenode.Options{Seen: func(protocol.Run) {
		l.mu.Lock()
		l.capped[carol] = true
		l.mu.Unlock()
	}})
	e.share("carol.tv", "stub-embed")
	e.grant(bob, "5")
	if r, a := e.sealedRunTo(bobKey, "stub-embed", "carol.tv", job, 100); r.status != 200 || a["charged"] != 0.0 {
		t.Fatalf("capped: %d %s", r.status, r.body)
	}
	if e.balance(bob) != 5*credits.Unit || len(l.releases) != 1 || l.releases[0] != credits.ReleaseEarnCap {
		t.Fatalf("bob %s releases %v", e.balance(bob), l.releases)
	}
	e.creditsOK()
}

// Plaintext never reaches another owner's device: in credits mode a plaintext request only uses the free tiers.
func TestCreditsPlaintextOnlyFree(t *testing.T) {
	e, _ := marketCreditsEnv(t, nil)
	bob, carol := e.owner("bob"), e.owner("carol")
	bobKey := e.ownerKey("bob-app", "client", bob)
	var mu sync.Mutex
	runs := 0
	e.sealedNode(carol, "carol.tv", fakenode.Options{Seen: func(protocol.Run) { mu.Lock(); runs++; mu.Unlock() }})
	e.share("carol.tv", "stub-embed")
	e.grant(bob, "5")
	if r, _ := e.run(bobKey); r.status != 412 || errCode(t, r) != "sealing_required" {
		t.Fatalf("plaintext to a priced device: %d %s", r.status, r.body)
	}
	mu.Lock()
	if runs != 0 {
		t.Fatal("plaintext reached another owner's device")
	}
	mu.Unlock()
	// /v1/route issues no ticket for a priced device; its relay candidate carries the table price.
	r := e.do("POST", "/v1/route", bobKey, []byte(`{"model":"stub-embed"}`))
	if strings.Contains(string(r.body), `"type":"direct"`) {
		t.Fatalf("priced direct ticket: %s", r.body)
	}
	// bob's own device takes plaintext and is free.
	e.sealedNode(bob, "bob.mac", fakenode.Options{})
	if r, a := e.run(bobKey); r.status != 200 || a.ServedBy != "bob.mac" || a.Charged != 0 || !a.Price.Own {
		t.Fatalf("own plaintext: %d %s", r.status, r.body)
	}
}

// The in-flight cap counts other owners' requests per node.
func TestCreditsNodeInFlight(t *testing.T) {
	e, _ := marketCreditsEnv(t, func(c *config.Config) { c.Market.NodeInFlight = 2 })
	s := e.srv
	if !s.acquireInFlight("n") || !s.acquireInFlight("n") || s.acquireInFlight("n") || s.inFlightRoom("n") {
		t.Fatal("cap of 2 not kept")
	}
	if !s.inFlightRoom("other") {
		t.Fatal("another node is limited")
	}
	s.releaseInFlight("n")
	if !s.inFlightRoom("n") || !s.acquireInFlight("n") {
		t.Fatal("slot not given back")
	}
	s.releaseInFlight("n")
	s.releaseInFlight("n")
	if s.mcache.inFlight["n"] != 0 {
		t.Fatalf("left %d", s.mcache.inFlight["n"])
	}
}

// Trusted groups in credits mode: a device shared in a group is free and comes after the buyer's own and before
// priced devices.
func TestCreditsGroupTierBeforePriced(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) {
		c.Accounts.Registration = store.RegistrationOpen
		c.Groups.Enabled = true
		c.Market.Enabled, c.Market.PriceTable = true, true
		c.Market.MinPrice, c.Market.MaxPrice = 1, 100
	})
	installMarketLedger(e)
	e.pushTable(`{"version":"t1","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"welcomeGrant":20,"models":{"stub-embed":1}}`)
	owner := map[string]int64{}
	for _, h := range []string{"alice", "bob"} {
		e.acctBrowser().register(newAuthenticator(), h, "")
	}
	users, _ := e.st.Users()
	for _, u := range users {
		owner[u.Handle] = u.Owner
	}
	carol := e.owner("carol")
	_, bobPi := e.sealedNode(owner["bob"], "bob.pi", fakenode.Options{})
	jobC, _ := e.sealedNode(carol, "carol.tv", fakenode.Options{})
	e.share("carol.tv", "stub-embed")
	g, err := e.st.CreateGroup(owner["bob"], "Family")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.InviteToGroup(owner["bob"], g.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	if err := e.st.AnswerGroupInvite(owner["alice"], g.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := e.st.ShareNode(owner["bob"], g.ID, bobPi, []string{"*"}); err != nil {
		t.Fatal(err)
	}
	_, aliceKey, err := e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: "alice-app", Kind: store.KindClient, Owner: owner["alice"],
		Scopes: []string{"*"}, Reach: store.ReachMarket, Shared: true})
	if err != nil {
		t.Fatal(err)
	}
	e.grant(owner["alice"], "5")
	st, ks, r := e.sealingKeys(aliceKey, "stub-embed")
	if st != 200 || strings.Join(nodesOf(ks), ",") != "bob.pi,carol.tv" || ks[0].Price["shared"] != true || ks[1].Price["credits"] == nil {
		t.Fatalf("group tier: %d %s", st, r.body)
	}
	e.sealedNode(owner["alice"], "alice.pc", fakenode.Options{})
	if _, ks, _ = e.sealingKeys(aliceKey, "stub-embed"); strings.Join(nodesOf(ks), ",") != "alice.pc,bob.pi,carol.tv" {
		t.Fatalf("tier order: %v", nodesOf(ks))
	}
	// The group device is free even with the priced one affordable; the priced one charges (alice also holds
	// her welcome grant, since she signed up after the table was pushed).
	before := e.balance(owner["alice"])
	if before != 25*credits.Unit {
		t.Fatalf("alice before %s", before)
	}
	if _, a := e.sealedRunTo(aliceKey, "stub-embed", "carol.tv", jobC, 100); a["charged"] != 1.0 {
		t.Fatalf("priced run: %v", a)
	}
	if e.balance(owner["alice"]) != before-credits.Unit {
		t.Fatalf("alice %s", e.balance(owner["alice"]))
	}
}

// The earn caps are checked for the request's own size class before it runs: an M request that an S-price check
// lets through but whose earn would cross the per-pair cap is refused, never served for free.
func TestCreditsEarnCapBySizeClassBeforeRun(t *testing.T) {
	e, l := marketCreditsEnv(t, func(c *config.Config) {
		c.Market.MaxEarnPerDay, c.Market.PairSharePercent = 10, 25 // pair cap 2.5 credits a day
	})
	bob, carol := e.owner("bob"), e.owner("carol")
	bobKey := e.ownerKey("bob-app", "client", bob)
	var seen int32
	job, _ := e.sealedNode(carol, "carol.tv", fakenode.Options{Seen: func(protocol.Run) { atomic.AddInt32(&seen, 1) }})
	e.share("carol.tv", "stub-embed")
	e.grant(bob, "30")
	if r, a := e.sealedRunTo(bobKey, "stub-embed", "carol.tv", job, 1000); r.status != 200 || a["charged"] != 1.0 { // pair at 0.85
		t.Fatalf("S run: %d %s", r.status, r.body)
	}
	if _, ks, r := e.sealingKeys(bobKey, "stub-embed"); len(ks) != 1 { // S still fits: offered
		t.Fatalf("offers: %s", r.body)
	}
	runs := atomic.LoadInt32(&seen)
	r, _ := e.sealedRunTo(bobKey, "stub-embed", "carol.tv", job, credits.SmallMax+1) // M: 4 credits, earn 3.4
	if r.status != 409 || !strings.Contains(string(r.body), "earn cap") {
		t.Fatalf("M over the pair cap: %d %s", r.status, r.body)
	}
	if atomic.LoadInt32(&seen) != runs || e.balance(bob) != 29*credits.Unit {
		t.Fatalf("served or charged: runs %d → %d, bob %s", runs, seen, e.balance(bob))
	}
	for _, reason := range l.releases {
		if reason == credits.ReleaseEarnCap {
			t.Fatal("served and released earn_cap")
		}
	}
}
