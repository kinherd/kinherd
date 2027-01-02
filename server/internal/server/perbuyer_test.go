// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/sealing"
)

// Per-buyer keys (market.perBuyerKeys, docs/E2E.md §3 "Per-buyer keys"), end to end: hub, fake node over the
// WebSocket, buyers' API calls.

type pbEntry struct {
	Node        string         `json:"node"`
	JobKey      sealing.JobKey `json:"jobKey"`
	Fingerprint string         `json:"fingerprint"`
	Price       map[string]any `json:"price"`
}

func (e *env) pbKeys(key, model string) ([]pbEntry, resp) {
	e.t.Helper()
	r := e.do("GET", "/v1/sealing/keys?model="+model, key, nil)
	if r.status != 200 {
		e.t.Fatalf("sealing keys: %d %s", r.status, r.body)
	}
	var out struct {
		Keys []pbEntry `json:"keys"`
	}
	if err := json.Unmarshal(r.body, &out); err != nil {
		e.t.Fatal(err)
	}
	return out.Keys, r
}

// pbRun seals a body to the bundle's job key under binding and runs it; the inner answer is nil when not sealed.
func (e *env) pbRun(key, model, binding string, jk sealing.JobKey, hdr ...string) (resp, map[string]any) {
	e.t.Helper()
	pub, err := jk.PublicKey()
	if err != nil {
		e.t.Fatal(err)
	}
	env, pending, err := sealing.SealRequest(pub, sealing.Binding{Node: binding, Model: model}, "image/jpeg", make([]byte, 100), time.Now())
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
	renv, _ := base64.StdEncoding.DecodeString(out.Sealed)
	_, inner, err := pending.OpenResponse(renv)
	if err != nil {
		e.t.Fatalf("open answer: %v", err)
	}
	var m map[string]any
	_ = json.Unmarshal(inner, &m)
	return r, m
}

// pbWatch counts jobKeyFor frames and records sealed run frames a fake node received.
type pbWatch struct {
	mu   sync.Mutex
	asks []string
	runs []protocol.Run
}

func (w *pbWatch) opts(o fakenode.Options) fakenode.Options {
	o.OnFrame = func(typ string, data []byte) {
		if typ == protocol.TypeJobKeyFor {
			var f protocol.JobKeyFor
			_ = json.Unmarshal(data, &f)
			w.mu.Lock()
			w.asks = append(w.asks, f.Buyer)
			w.mu.Unlock()
		}
	}
	o.Seen = func(r protocol.Run) { w.mu.Lock(); w.runs = append(w.runs, r); w.mu.Unlock() }
	return o
}

func (w *pbWatch) counts() (asks int, runs []protocol.Run) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.asks), append([]protocol.Run(nil), w.runs...)
}

var pbFeatures = []string{protocol.FeatureSealAlias, protocol.FeaturePerBuyerKeys}

// Flag off: a node that offers per-buyer keys is treated exactly as today: the shared alias, its own (v1) bundle,
// no jobKeyFor, no buyer on the run.
func TestPerBuyerKeysOffIsUnchanged(t *testing.T) {
	e, _ := marketCreditsEnv(t, nil)
	alice, bob := e.owner("alice"), e.owner("bob")
	var w pbWatch
	e.sealedNode(alice, "alice.tv", w.opts(fakenode.Options{Features: pbFeatures, PerBuyer: true}))
	e.share("alice.tv", "stub-embed")
	e.grant(bob, "30")
	bobKey := e.ownerKey("bob-app", "client", bob)
	alias := e.aliasOf("alice.tv")
	own := e.srv.nodes.JobKey("alice.tv")
	ks, r := e.pbKeys(bobKey, "stub-embed")
	if len(ks) != 1 || ks[0].Node != alias || ks[0].JobKey.V != sealing.V1 || ks[0].JobKey.KID != own.KID {
		t.Fatalf("flag off: %s", r.body)
	}
	noSeller(t, "keys", r.body)
	if rr, inner := e.pbRun(bobKey, "stub-embed", alias, ks[0].JobKey, "X-Request-ID", "off-1"); rr.status != 200 || inner["servedBy"] != alias {
		t.Fatalf("run: %d %s %v", rr.status, rr.body, inner)
	}
	if mr := e.do("GET", "/v1/models/stub-embed", bobKey, nil); !strings.Contains(string(mr.body), alias) {
		t.Fatalf("models: %s", mr.body)
	}
	asks, runs := w.counts()
	if asks != 0 || len(runs) != 1 || runs[0].Buyer != "" || runs[0].Alias != "" || runs[0].Bind != protocol.BindAlias {
		t.Fatalf("flag off sent per-buyer frames: %d asks, runs %+v", asks, runs)
	}
}

// Flag on: two buyers of the same device get different aliases, kids and device keys, none of them the node's own;
// each runs sealed to its own bundle, bound to its own alias; neither can use the other's kid or the node's own.
// Pins stay valid per buyer. The owner keeps the real name and the node's own bundle.
func TestPerBuyerKeysTwoBuyers(t *testing.T) {
	e, _ := marketCreditsEnv(t, func(c *config.Config) { c.Market.PerBuyerKeys = true })
	alice, bob, carol := e.owner("alice"), e.owner("bob"), e.owner("carol")
	var w pbWatch
	e.sealedNode(alice, "alice.tv", w.opts(fakenode.Options{Features: pbFeatures, PerBuyer: true}))
	e.share("alice.tv", "stub-embed")
	e.grant(bob, "30")
	e.grant(carol, "30")
	bobKey := e.ownerKey("bob-app", "client", bob, "*", ScopeNodesRead)
	carolKey := e.ownerKey("carol-app", "client", carol)
	shared := e.aliasOf("alice.tv")
	own := e.srv.nodes.JobKey("alice.tv")

	bk, br := e.pbKeys(bobKey, "stub-embed")
	ck, cr := e.pbKeys(carolKey, "stub-embed")
	if len(bk) != 1 || len(ck) != 1 {
		t.Fatalf("keys: %s / %s", br.body, cr.body)
	}
	b, c := bk[0], ck[0]
	for _, x := range []pbEntry{b, c} {
		if x.JobKey.V != sealing.V2 || x.JobKey.Validate(time.Now()) != nil || !strings.HasPrefix(x.Node, aliasPrefix) || x.Node == shared {
			t.Fatalf("per-buyer entry %+v", x)
		}
		if x.JobKey.KID == own.KID || x.JobKey.SameDevice(own) {
			t.Fatal("a buyer got the node's own job key or device key")
		}
	}
	if b.Node == c.Node || b.JobKey.KID == c.JobKey.KID || b.Fingerprint == c.Fingerprint || b.JobKey.Device.Pub == c.JobKey.Device.Pub ||
		b.JobKey.IAT == c.JobKey.IAT || b.JobKey.Exp == c.JobKey.Exp {
		t.Fatalf("two buyers share an identifier: %+v %+v", b, c)
	}
	for _, x := range [][]byte{br.body, cr.body} {
		noSeller(t, "keys", x)
		if strings.Contains(string(x), shared) || strings.Contains(string(x), own.KID) {
			t.Fatalf("shared alias or own kid in a buyer's keys: %s", x)
		}
	}
	// Every buyer-facing answer names the device by that buyer's alias.
	for _, p := range []string{"/v1/models", "/v1/models/stub-embed", "/v1/nodes"} {
		r := e.do("GET", p, bobKey, nil)
		if r.status != 200 || !strings.Contains(string(r.body), b.Node) || strings.Contains(string(r.body), c.Node) || strings.Contains(string(r.body), shared) {
			t.Fatalf("%s for bob: %d %s", p, r.status, r.body)
		}
		noSeller(t, p, r.body)
	}
	// Runs: each buyer to its own bundle and alias.
	r, inner := e.pbRun(bobKey, "stub-embed", b.Node, b.JobKey, "X-Request-ID", "bob-1")
	if r.status != 200 || inner["servedBy"] != b.Node || !strings.Contains(string(r.body), `"servedBy":"`+b.Node+`"`) {
		t.Fatalf("bob's run: %d %s %v", r.status, r.body, inner)
	}
	noSeller(t, "bob's run", r.body)
	if r, inner := e.pbRun(carolKey, "stub-embed", c.Node, c.JobKey, "X-Request-ID", "carol-1"); r.status != 200 || inner["servedBy"] != c.Node {
		t.Fatalf("carol's run: %d %s %v", r.status, r.body, inner)
	}
	// carol cannot use bob's kid, and nobody the node's own key
	if r, _ := e.pbRun(carolKey, "stub-embed", b.Node, b.JobKey, "X-Request-ID", "carol-2"); r.status != 409 || errCode(t, r) != "job_key_unknown" {
		t.Fatalf("carol with bob's kid: %d %s", r.status, r.body)
	}
	if r, _ := e.pbRun(bobKey, "stub-embed", shared, *own, "X-Request-ID", "bob-own"); r.status != 409 || errCode(t, r) != "job_key_unknown" {
		t.Fatalf("bob with the node's own kid: %d %s", r.status, r.body)
	}
	// a run bound to another name does not open (the node binds the run's alias only)
	if r, _ := e.pbRun(bobKey, "stub-embed", c.Node, b.JobKey, "X-Request-ID", "bob-wrong-bind"); r.status != 400 || errCode(t, r) != "sealed_invalid" {
		t.Fatalf("wrong binding: %d %s", r.status, r.body)
	}
	_, runs := w.counts()
	var pseudos []string
	for _, run := range runs {
		if run.Buyer == "" || run.Bind != protocol.BindAlias || !sealing.ValidBuyer(run.Buyer) {
			t.Fatalf("per-buyer run frame %+v", run)
		}
		if strings.Contains(run.Buyer, "bob") || strings.Contains(run.Buyer, "carol") {
			t.Fatal("pseudonym names the buyer")
		}
		pseudos = append(pseudos, run.Buyer)
	}
	if len(runs) < 3 || pseudos[0] == pseudos[1] || runs[0].Alias != b.Node || runs[1].Alias != c.Node {
		t.Fatalf("runs %+v", runs)
	}
	// Pinning per buyer: the same bundle again (cached, no new jobKeyFor), the same device key.
	asks, _ := w.counts()
	again, _ := e.pbKeys(bobKey, "stub-embed")
	if again[0].Fingerprint != b.Fingerprint || again[0].JobKey.KID != b.JobKey.KID || again[0].Node != b.Node {
		t.Fatal("bob's bundle changed")
	}
	if a2, _ := w.counts(); a2 != asks || asks != 2 {
		t.Fatalf("jobKeyFor frames: %d then %d, want 2 (one per buyer)", asks, a2)
	}
	// The owner: real name, the node's own bundle.
	aliceKey := e.ownerKey("alice-app", "client", alice)
	if ks, r := e.pbKeys(aliceKey, "stub-embed"); len(ks) != 1 || ks[0].Node != "alice.tv" || ks[0].JobKey.KID != own.KID {
		t.Fatalf("owner keys: %s", r.body)
	}
	e.creditsOK()
}

// The per-buyer device key survives the node reconnecting with the same device seed (pins stay valid); the job
// key is new (a new process never reuses one); the pseudonym is per buyer and per node key.
func TestPerBuyerKeysPinSurvivesReconnect(t *testing.T) {
	e, _ := marketCreditsEnv(t, func(c *config.Config) { c.Market.PerBuyerKeys = true })
	alice, bob := e.owner("alice"), e.owner("bob")
	k, tok, err := e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: "alice.tv", Kind: store.KindNode, Owner: alice})
	if err != nil {
		t.Fatal(err)
	}
	_, dev, _ := ed25519.GenerateKey(nil)
	connect := func() context.CancelFunc {
		job, _ := ecdh.X25519().GenerateKey(nil)
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			_ = fakenode.Run(ctx, fakenode.Options{HubURL: e.ts.URL, Token: tok, Name: "alice.tv", JobKey: job, DeviceKey: dev,
				Features: pbFeatures, PerBuyer: true})
		}()
		return cancel
	}
	stop := connect()
	waitJobKey(t, e, "alice.tv")
	e.share("alice.tv", "stub-embed")
	e.grant(bob, "30")
	bobKey := e.ownerKey("bob-app", "client", bob)
	first, _ := e.pbKeys(bobKey, "stub-embed")
	stop()
	for i := 0; e.srv.nodes.JobKey("alice.tv") != nil; i++ {
		if i > 300 {
			t.Fatal("node did not disconnect")
		}
		time.Sleep(10 * time.Millisecond)
	}
	stop = connect()
	t.Cleanup(stop)
	waitJobKey(t, e, "alice.tv")
	second, _ := e.pbKeys(bobKey, "stub-embed")
	if len(first) != 1 || len(second) != 1 || first[0].Fingerprint != second[0].Fingerprint || first[0].Node != second[0].Node {
		t.Fatalf("bob's pin or alias changed across a reconnect: %+v %+v", first, second)
	}
	if first[0].JobKey.KID == second[0].JobKey.KID {
		t.Fatal("a new node process reused a per-buyer job key")
	}
	// Paired again (a new node key, same device seed; the old pairing is gone): a new pseudonym, so a new per-buyer
	// device key and alias; the device starts unlinkable to its earlier identity.
	stop()
	for i := 0; e.srv.nodes.JobKey("alice.tv") != nil; i++ {
		if i > 300 {
			t.Fatal("node did not disconnect")
		}
		time.Sleep(10 * time.Millisecond)
	}
	_, tok2, err := e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: "alice.tv2", Kind: store.KindNode, Owner: alice})
	if err != nil {
		t.Fatal(err)
	}
	job2, _ := ecdh.X25519().GenerateKey(nil)
	ctx2, cancel2 := context.WithCancel(context.Background())
	t.Cleanup(cancel2)
	go func() {
		_ = fakenode.Run(ctx2, fakenode.Options{HubURL: e.ts.URL, Token: tok2, Name: "alice.tv2", JobKey: job2, DeviceKey: dev, Features: pbFeatures, PerBuyer: true})
	}()
	waitJobKey(t, e, "alice.tv2")
	e.share("alice.tv2", "stub-embed")
	again, _ := e.pbKeys(bobKey, "stub-embed")
	if len(again) != 1 || again[0].Fingerprint == second[0].Fingerprint || again[0].Node == second[0].Node {
		t.Fatalf("a device paired again kept its per-buyer identity: %+v", again)
	}
	pseudo := e.srv.buyerPseudonym(bob, k.ID)
	if !sealing.ValidBuyer(pseudo) || pseudo == e.srv.buyerPseudonym(alice, k.ID) || pseudo == e.srv.buyerPseudonym(bob, k.ID+1) {
		t.Fatal("pseudonym not per buyer and node key")
	}
}

// Flag on, older node (seal-alias only): today's behaviour (shared alias, own bundle); with
// market.requirePerBuyerKeys it is not offered to other accounts, while its owner still uses it.
func TestPerBuyerKeysOlderNode(t *testing.T) {
	e, _ := marketCreditsEnv(t, func(c *config.Config) { c.Market.PerBuyerKeys = true })
	alice, bob := e.owner("alice"), e.owner("bob")
	var w pbWatch
	e.sealedNode(alice, "alice.old", w.opts(fakenode.Options{Features: []string{protocol.FeatureSealAlias}}))
	e.share("alice.old", "stub-embed")
	e.grant(bob, "30")
	bobKey := e.ownerKey("bob-app", "client", bob)
	alias := e.aliasOf("alice.old")
	ks, r := e.pbKeys(bobKey, "stub-embed")
	if len(ks) != 1 || ks[0].Node != alias || ks[0].JobKey.V != sealing.V1 {
		t.Fatalf("older node: %s", r.body)
	}
	if r, inner := e.pbRun(bobKey, "stub-embed", alias, ks[0].JobKey, "X-Request-ID", "old-1"); r.status != 200 || inner["servedBy"] != alias {
		t.Fatalf("older node run: %d %s", r.status, r.body)
	}
	if asks, runs := w.counts(); asks != 0 || runs[0].Buyer != "" {
		t.Fatalf("older node got per-buyer frames: %d %+v", asks, runs)
	}

	s, _ := marketCreditsEnv(t, func(c *config.Config) { c.Market.PerBuyerKeys, c.Market.RequirePerBuyerKeys = true, true })
	carol, dan := s.owner("carol"), s.owner("dan")
	s.sealedNode(carol, "carol.old", fakenode.Options{Features: []string{protocol.FeatureSealAlias}})
	s.sealedNode(carol, "carol.new", fakenode.Options{Features: pbFeatures, PerBuyer: true})
	s.share("carol.old", "stub-embed")
	s.share("carol.new", "stub-embed")
	s.grant(dan, "30")
	danKey := s.ownerKey("dan-app", "client", dan)
	if ks, r := s.pbKeys(danKey, "stub-embed"); len(ks) != 1 || ks[0].JobKey.V != sealing.V2 {
		t.Fatalf("requirePerBuyerKeys: %s", r.body)
	}
	if r := s.do("GET", "/v1/nodes", danKey, nil); strings.Contains(string(r.body), s.aliasOf("carol.old")) || strings.Count(string(r.body), aliasPrefix) != 1 {
		t.Fatalf("requirePerBuyerKeys in /v1/nodes: %s", r.body)
	}
	carolKey := s.ownerKey("carol-app", "client", carol)
	if ks, r := s.pbKeys(carolKey, "stub-embed"); len(ks) != 2 {
		t.Fatalf("owner with requirePerBuyerKeys: %s", r.body)
	}
	if r := s.do("GET", "/v1/nodes", carolKey, nil); !strings.Contains(string(r.body), "carol.old") {
		t.Fatalf("owner's nodes: %s", r.body)
	}
}

// A node that does not answer jobKeyFor in time is left out of the buyer's key list (never shown with its own
// bundle), and the list comes back after about the timeout.
func TestPerBuyerKeysTimeout(t *testing.T) {
	e, _ := marketCreditsEnv(t, func(c *config.Config) { c.Market.PerBuyerKeys, c.Market.PerBuyerTimeoutMS = true, 200 })
	alice, bob := e.owner("alice"), e.owner("bob")
	e.sealedNode(alice, "alice.slow", fakenode.Options{Features: pbFeatures, PerBuyer: true, BuyerDelay: 3 * time.Second})
	e.share("alice.slow", "stub-embed")
	e.grant(bob, "30")
	bobKey := e.ownerKey("bob-app", "client", bob)
	start := time.Now()
	ks, r := e.pbKeys(bobKey, "stub-embed")
	if len(ks) != 0 || strings.Contains(string(r.body), e.srv.nodes.JobKey("alice.slow").KID) {
		t.Fatalf("slow node: %s", r.body)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("key list waited %s", d)
	}
}

// A node that answers with its own device key for a buyer (which would link buyers again) is refused.
func TestPerBuyerKeysRefusesOwnDeviceKey(t *testing.T) {
	e, _ := marketCreditsEnv(t, func(c *config.Config) { c.Market.PerBuyerKeys = true })
	alice, bob := e.owner("alice"), e.owner("bob")
	o := fakenode.Options{Features: pbFeatures, PerBuyer: true,
		BuyerAnswer: func(f protocol.JobKeyFor, hub string, _ *sealing.BuyerKeys) *protocol.BuyerJobKey {
			own := e.srv.nodes.JobKey("alice.lazy") // the v1 bundle, relabelled: neither v2 nor proven for the buyer
			c := *own
			c.V = sealing.V2
			return &protocol.BuyerJobKey{Type: protocol.TypeBuyerJobKey, Buyer: f.Buyer, Nonce: f.Nonce, JobKey: &c, Sig: "AAAA"}
		}}
	e.sealedNode(alice, "alice.lazy", o)
	e.share("alice.lazy", "stub-embed")
	e.grant(bob, "30")
	bobKey := e.ownerKey("bob-app", "client", bob)
	if ks, r := e.pbKeys(bobKey, "stub-embed"); len(ks) != 0 {
		t.Fatalf("own key accepted as a per-buyer key: %s", r.body)
	}
}

func TestPerBuyerAliasFor(t *testing.T) {
	off := &Server{st: newEnv(t, nil).st}
	if off.aliasFor(1, "alice.tv", 7, true) != off.nodeAlias("alice.tv", 7) {
		t.Fatal("flag off: per-buyer alias used")
	}
	on := &Server{st: off.st, cfg: config.Config{Market: config.Market{PerBuyerKeys: true}}}
	a, b := on.aliasFor(1, "alice.tv", 7, true), on.aliasFor(2, "alice.tv", 7, true)
	if a == b || a == on.nodeAlias("alice.tv", 7) || !strings.HasPrefix(a, aliasPrefix) || len(a) != len(aliasPrefix)+16 {
		t.Fatalf("per-buyer aliases %q %q", a, b)
	}
	if on.aliasFor(1, "alice.tv", 7, false) != on.nodeAlias("alice.tv", 7) {
		t.Fatal("an older node got a per-buyer alias")
	}
	if on.buyerPseudonym(1, 7) == on.buyerPseudonym(1, 8) {
		t.Fatal("one pseudonym for two node keys: sellers could match a buyer")
	}
}

// The listing-priced market (credits mode off) gives per-buyer bundles and aliases the same way.
func TestPerBuyerKeysListingMarket(t *testing.T) {
	e := newMarketEnv(t, func(c *config.Config) { c.Market.PerBuyerKeys = true })
	alice, bob, carol := e.owner("alice"), e.owner("bob"), e.owner("carol")
	e.sealedNode(alice, "alice.tv", fakenode.Options{Features: pbFeatures, PerBuyer: true})
	e.list("alice.tv", "stub-embed", 0, store.VisibilityMarket)
	bobKey := e.ownerKey("bob-app", "client", bob)
	carolKey := e.ownerKey("carol-app", "client", carol)
	bk, br := e.pbKeys(bobKey, "stub-embed")
	ck, _ := e.pbKeys(carolKey, "stub-embed")
	if len(bk) != 1 || len(ck) != 1 || bk[0].JobKey.V != sealing.V2 || bk[0].Node == ck[0].Node || bk[0].Fingerprint == ck[0].Fingerprint {
		t.Fatalf("listing market: %s", br.body)
	}
	if r, inner := e.pbRun(bobKey, "stub-embed", bk[0].Node, bk[0].JobKey); r.status != 200 || inner["servedBy"] != bk[0].Node {
		t.Fatalf("run: %d %s", r.status, r.body)
	}
	noSeller(t, "keys", br.body)
}

// Many silent nodes cost one timeout for the key list, not one per batch, and a node that just failed is not asked
// again at once.
func TestPerBuyerKeysFanOutOneDeadline(t *testing.T) {
	const timeout = 500 * time.Millisecond
	e, _ := marketCreditsEnv(t, func(c *config.Config) {
		c.Market.PerBuyerKeys, c.Market.PerBuyerTimeoutMS = true, int(timeout/time.Millisecond)
		c.Nodes.MaxNodes = 64
	})
	alice, bob := e.owner("alice"), e.owner("bob")
	for i := range 60 {
		name := "alice.slow" + strconv.Itoa(i)
		e.sealedNode(alice, name, fakenode.Options{Features: pbFeatures, PerBuyer: true, BuyerDelay: time.Minute})
		e.share(name, "stub-embed")
	}
	e.grant(bob, "30")
	bobKey := e.ownerKey("bob-app", "client", bob)
	start := time.Now()
	if ks, r := e.pbKeys(bobKey, "stub-embed"); len(ks) != 0 {
		t.Fatalf("silent nodes listed: %s", r.body)
	}
	if d := time.Since(start); d > 2*timeout+500*time.Millisecond {
		t.Fatalf("60 silent nodes took %s (timeout %s)", d, timeout)
	}
	start = time.Now()
	e.pbKeys(bobKey, "stub-embed")
	// asking again would wait the full timeout; the race detector on a busy runner may add a few hundred ms
	if d := time.Since(start); d > timeout*9/10 {
		t.Fatalf("failed nodes asked again at once: %s", d)
	}
}

// The number of a listing is the same for every buyer: the price of an answer has it only when the buyer knows the device
// by the name that all buyers get.
func TestPerBuyerKeysListingNumber(t *testing.T) {
	for _, perBuyer := range []bool{true, false} {
		for _, table := range []bool{true, false} { // with credits, and the market of listing prices
			e, _ := marketCreditsEnv(t, func(c *config.Config) { c.Market.PerBuyerKeys = perBuyer })
			e.srv.cfg.Market.PriceTable = table
			alice, bob := e.owner("alice"), e.owner("bob")
			e.sealedNode(alice, "alice.tv", fakenode.Options{Features: pbFeatures, PerBuyer: true})
			e.list("alice.tv", "stub-embed", credits.Unit, store.VisibilityMarket)
			e.grant(bob, "30")
			key := e.ownerKey("bob-app", "client", bob)
			ks, r := e.pbKeys(key, "stub-embed")
			if len(ks) != 1 {
				t.Fatalf("keys: %s", r.body)
			}
			run, _ := e.pbRun(key, "stub-embed", ks[0].Node, ks[0].JobKey, "X-Request-ID", "bob-1")
			route, _ := e.route(key, `{"model":"stub-embed"}`)
			for what, r := range map[string]resp{"run": run, "route": route} {
				if r.status != 200 || !strings.Contains(string(r.body), `"price":{"credits":1`) || strings.Contains(string(r.body), `"listing"`) == perBuyer {
					t.Errorf("per buyer %v, credits %v, %s: %d %s", perBuyer, table, what, r.status, r.body)
				}
			}
		}
	}
}
