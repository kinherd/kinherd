// SPDX-License-Identifier: Apache-2.0

package server

import (
	"crypto/ecdh"
	"encoding/base64"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/sealing"
)

// aliasOf is the alias other accounts know the connected node name by (alias.go).
func (e *env) aliasOf(name string) string {
	e.t.Helper()
	for _, n := range e.srv.nodes.Snapshot() {
		if n.Name == name {
			return e.srv.nodeAlias(n.Name, n.KeyID)
		}
	}
	e.t.Fatalf("no node %s", name)
	return ""
}

// sealedRunOpen seals n bytes to node's job key under binding, runs it and opens the sealed answer: the hub's
// answer and the node's inner JSON (nil when there is no sealed answer).
func (e *env) sealedRunOpen(key, model, binding string, job *ecdh.PrivateKey, n int, hdr ...string) (resp, map[string]any) {
	e.t.Helper()
	body := make([]byte, n)
	env, pending, err := sealing.SealRequest(job.PublicKey().Bytes(), sealing.Binding{Node: binding, Model: model}, "image/jpeg", body, time.Now())
	if err != nil {
		e.t.Fatal(err)
	}
	r := e.do("POST", "/v1/models/"+model+"/run", key, env, append([]string{"Content-Type", sealing.ContentType}, hdr...)...)
	var out struct {
		Sealed string `json:"sealed"`
	}
	if json.Unmarshal(r.body, &out) != nil || out.Sealed == "" {
		return r, nil
	}
	renv, err := base64.StdEncoding.DecodeString(out.Sealed)
	if err != nil {
		e.t.Fatal(err)
	}
	_, inner, err := pending.OpenResponse(renv)
	if err != nil {
		e.t.Fatalf("open answer: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(inner, &m); err != nil {
		e.t.Fatal(err)
	}
	return r, m
}

// noSeller fails when a buyer-facing body names the seller's account ("alice") or device ("tv", "alice.tv").
func noSeller(t *testing.T, what string, body []byte) {
	t.Helper()
	b := string(body)
	if strings.Contains(b, "alice") || strings.Contains(b, `"tv"`) || strings.Contains(b, ".tv") {
		t.Fatalf("%s names the seller: %s", what, b)
	}
}

// A buyer never learns the seller's account handle or device name (CLOUD-01): /v1/models, /v1/models/{id},
// /v1/nodes (also with nodes:read), /v1/sealing/keys, the run answer's servedBy and messages, and the sealed answer
// of a node with the seal-alias feature all name another account's device by its alias. Its owner still sees the
// real name, and the alias is what the node opens.
func TestSellerAliasHidesSellerFromBuyer(t *testing.T) {
	e, _ := marketCreditsEnv(t, nil)
	alice, bob := e.owner("alice"), e.owner("bob")
	var mu sync.Mutex
	var welcome protocol.Welcome
	job, _ := e.sealedNode(alice, "alice.tv", fakenode.Options{Features: []string{protocol.FeatureSealAlias},
		OnWelcome: func(w protocol.Welcome) { mu.Lock(); welcome = w; mu.Unlock() }})
	e.share("alice.tv", "stub-embed")
	e.grant(bob, "30")
	bobKey := e.ownerKey("bob-app", "client", bob)
	bobReader := e.ownerKey("bob-reader", "client", bob, "*", ScopeNodesRead)
	alias := e.aliasOf("alice.tv")
	if !strings.HasPrefix(alias, aliasPrefix) || len(alias) != len(aliasPrefix)+16 || strings.Contains(alias, "alice") {
		t.Fatalf("alias %q", alias)
	}
	mu.Lock()
	w := welcome
	mu.Unlock()
	if w.Node != "alice.tv" || w.SealAlias != alias || !w.RoutesOnServing {
		t.Fatalf("welcome node %q alias %q, want alice.tv %q", w.Node, w.SealAlias, alias)
	}

	for _, p := range []string{"/v1/models", "/v1/models/stub-embed", "/v1/nodes"} {
		for _, k := range []string{bobKey, bobReader} {
			r := e.do("GET", p, k, nil)
			if r.status != 200 || !strings.Contains(string(r.body), alias) {
				t.Fatalf("%s: %d %s", p, r.status, r.body)
			}
			noSeller(t, p, r.body)
		}
	}
	st, ks, r := e.sealingKeys(bobKey, "stub-embed")
	if st != 200 || len(ks) != 1 || ks[0].Node != alias {
		t.Fatalf("sealing keys: %d %s", st, r.body)
	}
	noSeller(t, "sealing keys", r.body)

	// The run is bound to the alias, which the node opens; nothing in the answer, clear or sealed, names alice.
	r, inner := e.sealedRunOpen(bobKey, "stub-embed", alias, job, 1000, "X-Request-ID", "bob-alias-1")
	if r.status != 200 || inner == nil || inner["servedBy"] != alias {
		t.Fatalf("sealed run: %d %s inner %v", r.status, r.body, inner)
	}
	noSeller(t, "run answer", r.body)
	b, _ := json.Marshal(inner)
	noSeller(t, "sealed answer", b)
	// a buyer who guesses the seller's real name gets no confirmation: the node opens only the alias it was told
	if r, inner := e.sealedRunOpen(bobKey, "stub-embed", "alice.tv", job, 1000, "X-Request-ID", "bob-guess-1"); r.status == 200 || inner != nil {
		t.Fatalf("a real-name-bound request from another account opened: %d %s", r.status, r.body)
	} else if r.status != 400 || errCode(t, r) != "sealed_invalid" {
		t.Fatalf("guess refusal: %d %s", r.status, r.body)
	}
	noSeller(t, "guess refusal", r.body)
	// A refusal names the device by its alias too (size M is over X-Max-Price; S is not, so it is offered).
	r, _ = e.sealedRunOpen(bobKey, "stub-embed", alias, job, 70<<10, "X-Max-Price", "2", "X-Request-ID", "bob-alias-2")
	if r.status != 402 || errCode(t, r) != "max_price_exceeded" || !strings.Contains(string(r.body), alias) {
		t.Fatalf("max price: %d %s", r.status, r.body)
	}
	noSeller(t, "refusal", r.body)

	// The owner sees and binds the real name, and the node still opens it.
	aliceKey := e.ownerKey("alice-app", "client", alice)
	if _, ks, r := e.sealingKeys(aliceKey, "stub-embed"); len(ks) != 1 || ks[0].Node != "alice.tv" || ks[0].Price["own"] != true {
		t.Fatalf("owner keys: %s", r.body)
	}
	if r, inner := e.sealedRunOpen(aliceKey, "stub-embed", "alice.tv", job, 100); r.status != 200 || inner == nil ||
		!strings.Contains(string(r.body), `"servedBy":"alice.tv"`) {
		t.Fatalf("owner run: %d %s", r.status, r.body)
	}
	// The alias is stable: it comes from the secret stored in the hub's database, not from this process.
	var keyID int64
	for _, n := range e.srv.nodes.Snapshot() {
		if n.Name == "alice.tv" {
			keyID = n.KeyID
		}
	}
	if a2 := (&Server{st: e.st}).nodeAlias("alice.tv", keyID); a2 != alias || e.st.Meta(aliasMetaKey) == "" {
		t.Fatalf("alias changed with a new process on the same database: %s %s", a2, alias)
	}
	e.creditsOK()
}

// An older node (no seal-alias feature) opens only its real name: by default it is still offered, under its real
// name in /v1/sealing/keys (the binding) and its alias everywhere else, and gets no sealAlias in its welcome. With
// market.requireSealAlias it is not offered to other accounts at all, while its owner still uses it.
func TestSellerAliasOlderNodes(t *testing.T) {
	e, _ := marketCreditsEnv(t, nil)
	alice, bob := e.owner("alice"), e.owner("bob")
	var mu sync.Mutex
	var welcome protocol.Welcome
	job, _ := e.sealedNode(alice, "alice.tv", fakenode.Options{OnWelcome: func(w protocol.Welcome) { mu.Lock(); welcome = w; mu.Unlock() }})
	e.share("alice.tv", "stub-embed")
	e.grant(bob, "30")
	bobKey := e.ownerKey("bob-app", "client", bob)
	alias := e.aliasOf("alice.tv")
	mu.Lock()
	if welcome.SealAlias != "" {
		t.Fatalf("older node got an alias: %+v", welcome)
	}
	mu.Unlock()
	r := e.do("GET", "/v1/models", bobKey, nil)
	if !strings.Contains(string(r.body), alias) {
		t.Fatalf("models: %s", r.body)
	}
	noSeller(t, "models", r.body)
	if _, ks, r := e.sealingKeys(bobKey, "stub-embed"); len(ks) != 1 || ks[0].Node != "alice.tv" {
		t.Fatalf("older node binding: %s", r.body)
	}
	r, inner := e.sealedRunOpen(bobKey, "stub-embed", "alice.tv", job, 1000)
	if r.status != 200 || inner == nil || !strings.Contains(string(r.body), `"servedBy":"`+alias+`"`) {
		t.Fatalf("older node run: %d %s", r.status, r.body)
	}
	// An alias-bound request does not open on an older node.
	if r, _ := e.sealedRunOpen(bobKey, "stub-embed", alias, job, 1000); r.status != 400 || errCode(t, r) != "sealed_invalid" {
		t.Fatalf("alias on older node: %d %s", r.status, r.body)
	}
	noSeller(t, "refused alias run", r.body)

	s := newEnvRequireAlias(t)
	carol, dan := s.owner("carol"), s.owner("dan")
	s.sealedNode(carol, "carol.old", fakenode.Options{})
	s.sealedNode(carol, "carol.new", fakenode.Options{Features: []string{protocol.FeatureSealAlias}})
	s.share("carol.old", "stub-embed")
	s.share("carol.new", "stub-embed")
	s.grant(dan, "30")
	danKey := s.ownerKey("dan-app", "client", dan)
	if _, ks, r := s.sealingKeys(danKey, "stub-embed"); len(ks) != 1 || ks[0].Node != s.aliasOf("carol.new") || strings.Contains(string(r.body), "carol") {
		t.Fatalf("requireSealAlias: %s", r.body)
	}
	carolKey := s.ownerKey("carol-app", "client", carol)
	if _, ks, r := s.sealingKeys(carolKey, "stub-embed"); len(ks) != 2 {
		t.Fatalf("owner with requireSealAlias: %s", r.body)
	}
}

func newEnvRequireAlias(t *testing.T) *env {
	e, _ := marketCreditsEnv(t, func(c *config.Config) { c.Market.RequireSealAlias = true })
	return e
}

// A device shared with the buyer's account in a trusted group (for any model) is named by its real name in every
// answer to that buyer, also for a model it sells on the market: one device never shows up under both names.
func TestSellerAliasNotUsedForAGroupDevice(t *testing.T) {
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
	job, _ := e.sealedNode(owner["bob"], "bob.pi", fakenode.Options{Features: []string{protocol.FeatureSealAlias}})
	e.share("bob.pi", "stub-embed")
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
	var piKey int64
	for _, n := range e.srv.nodes.Snapshot() {
		if n.Name == "bob.pi" {
			piKey = n.KeyID
		}
	}
	if err := e.st.ShareNode(owner["bob"], g.ID, piKey, []string{"other-model"}); err != nil { // shared for another model only
		t.Fatal(err)
	}
	aliceKey := e.ownerKey("alice-app", "client", owner["alice"], "*", ScopeNodesRead)
	e.grant(owner["alice"], "5")
	if _, ks, r := e.sealingKeys(aliceKey, "stub-embed"); len(ks) != 1 || ks[0].Node != "bob.pi" || ks[0].Price["credits"] == nil {
		t.Fatalf("group member's market view: %s", r.body)
	}
	for _, p := range []string{"/v1/models/stub-embed", "/v1/nodes"} {
		if r := e.do("GET", p, aliceKey, nil); r.status != 200 || !strings.Contains(string(r.body), `"bob.pi"`) || strings.Contains(string(r.body), aliasPrefix) {
			t.Fatalf("%s for a group member: %d %s", p, r.status, r.body)
		}
	}
	if r, inner := e.sealedRunOpen(aliceKey, "stub-embed", "bob.pi", job, 100); r.status != 200 || inner["servedBy"] != "bob.pi" {
		t.Fatalf("group member's run: %d %s %v", r.status, r.body, inner)
	}
	// someone outside the group still gets only the alias
	carol := e.owner("carol")
	carolKey := e.ownerKey("carol-app", "client", carol, "*", ScopeNodesRead)
	e.grant(carol, "5")
	alias := e.aliasOf("bob.pi")
	if _, ks, r := e.sealingKeys(carolKey, "stub-embed"); len(ks) != 1 || ks[0].Node != alias {
		t.Fatalf("outsider's view: %s", r.body)
	}
	if r := e.do("GET", "/v1/nodes", carolKey, nil); !strings.Contains(string(r.body), alias) || strings.Contains(string(r.body), "bob.pi") {
		t.Fatalf("outsider's nodes: %s", r.body)
	}
}

func TestRedactNodesLongestNameFirst(t *testing.T) {
	ri := &reqInfo{shown: map[string]string{"alice.tv": "dev-aaaa", "alice.tv2": "dev-bbbb"}}
	for range 50 { // map order is random: every order must give the same answer
		if got := ri.redactNodes("node alice.tv2 did not answer in time; alice.tv busy"); got != "node dev-bbbb did not answer in time; dev-aaaa busy" {
			t.Fatalf("redacted %q", got)
		}
	}
}
