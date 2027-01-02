// SPDX-License-Identifier: Apache-2.0

package server

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/ticket"
)

// ownerKey creates a key for owner. With the marketplace on (newMarketEnv) client keys opt in to other owners'
// listings (reach "market"); otherwise they get the default reach, own nodes only.
func (e *env) ownerKey(name, kind string, owner int64, scopes ...string) string {
	e.t.Helper()
	reach := ""
	if e.cfg.Market.Enabled && kind == store.KindClient {
		reach = store.ReachMarket
	}
	return e.reachKey(name, kind, owner, reach, scopes...)
}

// reachKey creates a key for owner with an explicit reach ("" = default).
func (e *env) reachKey(name, kind string, owner int64, reach string, scopes ...string) string {
	e.t.Helper()
	if len(scopes) == 0 {
		scopes = []string{"*"}
	}
	_, secret, err := e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: name, Kind: kind, Owner: owner, Scopes: scopes, Reach: reach})
	if err != nil {
		e.t.Fatal(err)
	}
	return secret
}

// newMarketEnv is newEnv with the marketplace on (market.enabled), as before it became opt-in.
func newMarketEnv(t *testing.T, mut func(*config.Config)) *env {
	return newEnv(t, func(c *config.Config) {
		c.Market.Enabled = true
		if mut != nil {
			mut(c)
		}
	})
}

func (e *env) owner(name string) int64 {
	e.t.Helper()
	o, err := e.st.CreateOwner(name)
	if err != nil {
		e.t.Fatal(err)
	}
	return o.ID
}

func (e *env) list(node, model string, price credits.Micro, vis string) store.Listing {
	e.t.Helper()
	o, err := e.st.NodeOwner(node)
	if err != nil {
		e.t.Fatal(err)
	}
	l, err := e.st.UpsertListing(store.Listing{Owner: o, Node: node, Model: model, Price: price, Enabled: true, Visibility: vis})
	if err != nil {
		e.t.Fatal(err)
	}
	return l
}

func (e *env) balance(owner int64) credits.Micro {
	e.t.Helper()
	b, err := e.st.Balance(owner)
	if err != nil {
		e.t.Fatal(err)
	}
	return b
}

func (e *env) ledgerOK() {
	e.t.Helper()
	if err := e.st.LedgerCheck(); err != nil {
		e.t.Fatal(err)
	}
}

type runAnswer struct {
	ServedBy string
	Charged  float64
	Price    struct {
		Credits float64
		Listing *int64
		Own     bool
	}
}

func (e *env) run(key string, hdr ...string) (resp, runAnswer) {
	e.t.Helper()
	r := e.do("POST", "/v1/models/stub-embed/run", key, jpegBytes(e.t), hdr...)
	var a runAnswer
	_ = json.Unmarshal(r.body, &a)
	return r, a
}

func TestMarketRelayCharging(t *testing.T) {
	e := newMarketEnv(t, nil)
	bob := e.owner("bob")
	e.directNode("tv", "", fakenode.Options{}) // home's node
	bobKey := e.ownerKey("bob-app", "client", bob)
	homeKey := e.key("home-app", "client", []string{"*"}, 0)

	// Not listed: private, only home's keys see it (free).
	if r, _ := e.run(bobKey); r.status != 404 || errCode(t, r) != "model_not_found" {
		t.Fatalf("unlisted: %d %s", r.status, r.body)
	}
	if r := e.do("GET", "/v1/models", bobKey, nil); strings.Contains(string(r.body), "stub-embed") {
		t.Fatalf("bob sees a private model: %s", r.body)
	}
	if r, a := e.run(homeKey); r.status != 200 || a.Charged != 0 || !a.Price.Own {
		t.Fatalf("own: %d %s", r.status, r.body)
	}
	l := e.list("tv", "stub-embed", 1000, store.VisibilityMarket) // 0.001 credits
	if r := e.do("GET", "/v1/models", bobKey, nil); !strings.Contains(string(r.body), "stub-embed") {
		t.Fatalf("bob does not see the market model: %s", r.body)
	}
	// No credits yet.
	if r, _ := e.run(bobKey); r.status != 402 || errCode(t, r) != "insufficient_credits" {
		t.Fatalf("broke: %d %s", r.status, r.body)
	}
	if r := e.do("POST", fmt.Sprintf("/v1/admin/owners/%d/grant", bob), adminKey, []byte(`{"credits":"0.01","ref":"topup-1"}`)); r.status != 200 {
		t.Fatalf("grant: %d %s", r.status, r.body)
	}
	// The same grant ref again changes nothing.
	if r := e.do("POST", fmt.Sprintf("/v1/admin/owners/%d/grant", bob), adminKey, []byte(`{"credits":"0.01","ref":"topup-1"}`)); r.status != 200 ||
		!strings.Contains(string(r.body), `"duplicate":true`) {
		t.Fatalf("duplicate grant: %d %s", r.status, r.body)
	}
	r, a := e.run(bobKey, "X-Request-ID", "bob-request-0001")
	if r.status != 200 || a.Charged != 0.001 || a.Price.Credits != 0.001 || a.Price.Listing == nil || *a.Price.Listing != l.ID || a.ServedBy != e.aliasOf("tv") {
		t.Fatalf("paid run: %d %s", r.status, r.body)
	}
	if e.balance(bob) != 9000 || e.balance(store.HomeOwner) != 850 {
		t.Fatalf("balances bob %s home %s", e.balance(bob), e.balance(store.HomeOwner))
	}
	if p, _ := e.st.PlatformBalance(); p != 150 {
		t.Fatalf("platform fee %s", p)
	}
	// A retry with the same request id is never charged twice.
	if r, _ := e.run(bobKey, "X-Request-ID", "bob-request-0001"); r.status != 409 || errCode(t, r) != "duplicate_request" {
		t.Fatalf("retry: %d %s", r.status, r.body)
	}
	if e.balance(bob) != 9000 {
		t.Fatalf("retry charged: %s", e.balance(bob))
	}
	// maxPrice: header and key default.
	if r, _ := e.run(bobKey, "X-Max-Price", "0.0005"); r.status != 402 || errCode(t, r) != "max_price_exceeded" {
		t.Fatalf("max price: %d %s", r.status, r.body)
	}
	if r, _ := e.run(bobKey, "X-Max-Price", "1e-3"); r.status != 400 {
		t.Fatalf("bad header: %d", r.status)
	}
	capKey := e.ownerKey("bob-capped", "client", bob)
	k, _ := e.st.ListKeys(false)
	var capID int64
	for _, x := range k {
		if x.Name == "bob-capped" {
			capID = x.ID
		}
	}
	if r := e.do("PATCH", fmt.Sprintf("/v1/admin/keys/%d", capID), adminKey, []byte(`{"maxPrice":0.0001,"routing":"cheapest"}`)); r.status != 200 {
		t.Fatalf("patch key: %d %s", r.status, r.body)
	}
	if r, _ := e.run(capKey); r.status != 402 || errCode(t, r) != "max_price_exceeded" {
		t.Fatalf("key maxPrice: %d %s", r.status, r.body)
	}
	if r, _ := e.run(capKey, "X-Max-Price", "0.002"); r.status != 200 {
		t.Fatalf("header overrides key maxPrice: %d %s", r.status, r.body)
	}
	// The owner's own key never pays its own listing.
	if r, a := e.run(homeKey); r.status != 200 || a.Charged != 0 || !a.Price.Own {
		t.Fatalf("own listed: %d %s", r.status, r.body)
	}
	// Wallet, spend and earnings, read by the owners' own keys.
	var w struct {
		Balance float64
		History []store.WalletEntry
	}
	if r := e.do("GET", "/v1/wallet", bobKey, nil); r.status != 200 || json.Unmarshal(r.body, &w) != nil || w.Balance != 0.008 || len(w.History) != 3 {
		t.Fatalf("wallet: %d %s", r.status, r.body)
	}
	if r := e.do("GET", "/v1/spend", bobKey, nil); r.status != 200 || !strings.Contains(string(r.body), `"total":{"requests":2,"spent":0.002}`) {
		t.Fatalf("spend: %s", r.body)
	}
	if r := e.do("GET", "/v1/earnings", homeKey, nil); r.status != 200 || !strings.Contains(string(r.body), `"total":{"fee":0.0003,"gross":0.002,"net":0.0017,"requests":2}`) {
		t.Fatalf("earnings: %s", r.body)
	}
	// A node key reads its owner's data too; the admin picks the owner.
	if r := e.do("GET", fmt.Sprintf("/v1/wallet?owner=%d", bob), adminKey, nil); !strings.Contains(string(r.body), `"balance":0.008`) {
		t.Fatalf("admin wallet: %s", r.body)
	}
	if r := e.do("GET", "/v1/wallet?owner=99", adminKey, nil); r.status != 404 {
		t.Fatalf("unknown owner: %d", r.status)
	}
	e.ledgerOK()
}

func TestMarketRefundOnFailure(t *testing.T) {
	e := newMarketEnv(t, nil)
	bob := e.owner("bob")
	var mu sync.Mutex
	fail := true
	e.directNode("tv", "", fakenode.Options{Handle: func(c *websocket.Conn, run protocol.Run) (protocol.Result, bool) {
		mu.Lock()
		defer mu.Unlock()
		if fail {
			return protocol.Result{Status: 500, Body: json.RawMessage(`{"error":{"code":"inference_failed","message":"boom"}}`)}, true
		}
		return protocol.Result{Status: 200, Body: json.RawMessage(`{"output":{"embedding":[1,2]}}`)}, true
	}})
	e.list("tv", "stub-embed", 2500, store.VisibilityMarket)
	_ = e.st.Grant(bob, 10_000, "g", "")
	key := e.ownerKey("bob-app", "client", bob)
	r, a := e.run(key, "X-Request-ID", "req-failing-001")
	if r.status != 500 || a.Charged != 0 {
		t.Fatalf("failing run: %d %s", r.status, r.body)
	}
	if e.balance(bob) != 10_000 {
		t.Fatalf("not refunded: %s", e.balance(bob))
	}
	// A retry of the failed request id runs again and is charged once.
	mu.Lock()
	fail = false
	mu.Unlock()
	if r, a := e.run(key, "X-Request-ID", "req-failing-001"); r.status != 200 || a.Charged != 0.0025 {
		t.Fatalf("retry after failure: %d %s", r.status, r.body)
	}
	if r, _ := e.run(key, "X-Request-ID", "req-failing-001"); r.status != 409 {
		t.Fatalf("retry after success: %d", r.status)
	}
	if e.balance(bob) != 7500 {
		t.Fatalf("bob %s", e.balance(bob))
	}
	// Concurrent requests never overdraw: 7500 covers 3 of 8.
	var wg sync.WaitGroup
	var mu2 sync.Mutex
	codes := map[int]int{}
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, _ := e.run(key)
			mu2.Lock()
			codes[r.status]++
			mu2.Unlock()
		}()
	}
	wg.Wait()
	if codes[200] != 3 || codes[402] != 5 || e.balance(bob) != 0 {
		t.Fatalf("concurrent: %v balance %s", codes, e.balance(bob))
	}
	e.ledgerOK()
}

func TestMarketRoutingPreferenceAndVisibility(t *testing.T) {
	e := newMarketEnv(t, nil)
	bob, carol, dave := e.owner("bob"), e.owner("carol"), e.owner("dave")
	e.directNode("a-pricey", e.ownerKey("a-pricey", "node", carol), fakenode.Options{})
	e.directNode("b-cheap", e.ownerKey("b-cheap", "node", dave), fakenode.Options{})
	e.directNode("c-private", e.ownerKey("c-private", "node", carol), fakenode.Options{})
	e.directNode("d-off", e.ownerKey("d-off", "node", dave), fakenode.Options{})
	e.list("a-pricey", "stub-embed", 9000, store.VisibilityMarket)
	e.list("b-cheap", "stub-embed", 1000, store.VisibilityMarket)
	e.list("c-private", "stub-embed", 100, store.VisibilityPrivate)
	off := e.list("d-off", "stub-embed", 100, store.VisibilityMarket)
	off.Enabled = false
	if _, err := e.st.UpsertListing(off); err != nil {
		t.Fatal(err)
	}
	_ = e.st.Grant(bob, credits.Unit, "g", "")
	key := e.ownerKey("bob-app", "client", bob)
	served := func(hdr ...string) string {
		t.Helper()
		r, a := e.run(key, hdr...)
		if r.status != 200 {
			t.Fatalf("run %v: %d %s", hdr, r.status, r.body)
		}
		return a.ServedBy
	}
	// balanced (default): equal unknown latency → the cheaper one; cheapest: the cheaper one; fastest: the hub's
	// ranking (no latency yet → by name). Private and disabled listings are never used.
	for i := 0; i < 5; i++ {
		if s := served(); s != e.aliasOf("b-cheap") {
			t.Fatalf("balanced served %s", s)
		}
	}
	if s := served("X-Routing", "cheapest"); s != e.aliasOf("b-cheap") {
		t.Fatalf("cheapest served %s", s)
	}
	if s := served("X-Max-Price", "0.002", "X-Routing", "fastest"); s != e.aliasOf("b-cheap") {
		t.Fatalf("fastest under maxPrice served %s", s)
	}
	// carol's own key uses her private node for free, never dave's cheaper market listing first when hers is free.
	carolKey := e.ownerKey("carol-app", "client", carol)
	if r, a := e.run(carolKey); r.status != 200 || (a.ServedBy != "c-private" && a.ServedBy != "a-pricey") || a.Charged != 0 {
		t.Fatalf("carol: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/v1/models/stub-embed/run", key, jpegBytes(t), "X-Routing", "random"); r.status != 400 {
		t.Fatalf("bad routing: %d", r.status)
	}
	// Route candidates carry the relay price of the preferred listing.
	r, ra := e.route(key, `{"model":"stub-embed","preference":"cheapest"}`)
	if r.status != 200 || len(ra.Candidates) != 1 || ra.Candidates[0].Price.Credits != 0.001 {
		t.Fatalf("route: %d %s", r.status, r.body)
	}
	if r, _ := e.route(key, `{"model":"stub-embed","maxPrice":0.0001}`); r.status != 402 || errCode(t, r) != "max_price_exceeded" {
		t.Fatalf("route maxPrice: %d %s", r.status, r.body)
	}
	if r, _ := e.route(key, `{"model":"stub-embed","preference":"nope"}`); r.status != 400 {
		t.Fatalf("route bad preference: %d", r.status)
	}
	// Moving a node to another owner voids its old listing.
	var id int64
	ks, _ := e.st.ListKeys(false)
	for _, k := range ks {
		if k.Name == "b-cheap" {
			id = k.ID
		}
	}
	if r := e.do("PATCH", fmt.Sprintf("/v1/admin/keys/%d", id), adminKey, []byte(fmt.Sprintf(`{"owner":%d}`, carol))); r.status != 200 {
		t.Fatalf("move: %d %s", r.status, r.body)
	}
	if s := served(); s != e.aliasOf("a-pricey") {
		t.Fatalf("after move served %s", s)
	}
	e.ledgerOK()
}

// Other accounts' devices are relay only in the listing-priced market too (docs/E2E.md §3, *Direct tickets*);
// priced tickets an older hub issued still settle through the usage ingest.
func TestMarketDirectSettlement(t *testing.T) {
	e := newMarketEnv(t, nil)
	bob := e.owner("bob")
	out := make(chan any, 4)
	e.directNode("tv", "", fakenode.Options{Outbox: out, Direct: &protocol.Direct{Endpoints: []string{"https://192.168.100.3:9443"}, CertSha256: certA,
		Subnets: []string{"192.168.100.0/24"}}})
	l := e.list("tv", "stub-embed", 1000, store.VisibilityMarket)
	_ = e.st.Grant(bob, 10_000, "g", "")
	bk, key, err := e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: "bob-app", Kind: "client", Owner: bob, Scopes: []string{"*"}, Reach: store.ReachMarket})
	if err != nil {
		t.Fatal(err)
	}
	// Another account's listed device near the buyer is relay only: no ticket names it, nothing is held, and the
	// answer has the relay candidate with the listing's price.
	r, a := e.route(key, `{"model":"stub-embed","client":{"addrs":["192.168.100.78"]}}`)
	if r.status != 200 || len(directNodes(a)) != 0 || len(a.Candidates) != 1 || a.Candidates[0].Type != "relay" ||
		a.Candidates[0].Price.Credits != 0.001 || a.DirectUnavailable != "no_node_near" || a.Reusable || strings.Contains(string(r.body), "192.168.100.3") {
		t.Fatalf("route: %d %s", r.status, r.body)
	}
	if e.balance(bob) != 10_000 {
		t.Fatalf("route held credits: %s", e.balance(bob))
	}
	// A priced ticket an older hub issued before the upgrade (10 uses at 0.001, all held) still settles: the usage
	// ingest keeps the receipt checks, the late-use charge and the hold expiry until such tickets are gone.
	tok, p, rk := e.legacyPricedTicket(bob, bk, "tv", l, 10)
	if p.Uses != 10 || p.Price != 1000 || p.Listing != l.ID {
		t.Fatalf("ticket %+v", p)
	}
	if len(rk) != 32 || p.Rpk != base64.StdEncoding.EncodeToString(ed25519.NewKeyFromSeed(rk).Public().(ed25519.PublicKey)) {
		t.Fatalf("receipt key rpk %q", p.Rpk)
	}
	body := ticket.BodySha256([]byte("jpeg bytes"))
	use := func(seq, status int, ms int64, receipt string) protocol.DirectUsageItem {
		return protocol.DirectUsageItem{Jti: p.Jti, Seq: seq, Model: "stub-embed", Status: status, MS: ms, Receipt: receipt, BodySha256: body}
	}
	rcpt := func(seq int) string { return ticket.Receipt(rk, p.Jti, seq, body) }
	if e.balance(bob) != 0 {
		t.Fatalf("not held: %s", e.balance(bob))
	}
	// The node verifies it as the Android node does (unknown fields ignored by older verifiers).
	// The node refuses a use without the buyer's receipt for its next use, then serves receipted ones.
	v := e.ticketVerifier("tv")
	if _, _, err := v.Use(tok, "stub-embed"); !errors.Is(err, ticket.ErrReceipt) {
		t.Fatalf("unreceipted use: %v", err)
	}
	for i := 1; i <= 3; i++ {
		if _, seq, err := v.UseWithReceipt(tok, "stub-embed", rcpt(i), body); err != nil || seq != i {
			t.Fatal(err)
		}
	}
	// Uses 1 and 2 served with receipts, 3 failed; seq 2 again and seq 11 are ignored. Uses 4–6 come without a
	// receipt, with a receipt for another seq, and with one over another body: the node cannot invent them, so
	// they are recorded as unverified and never charged.
	out <- protocol.DirectUsage{Type: protocol.TypeDirectUse, Items: []protocol.DirectUsageItem{
		use(1, 200, 22, rcpt(1)), use(2, 200, 22, rcpt(2)), use(2, 200, 22, rcpt(2)), use(3, 500, 2, rcpt(3)), use(11, 200, 2, rcpt(11)),
		use(4, 200, 22, ""), use(5, 200, 22, rcpt(1)),
		{Jti: p.Jti, Seq: 6, Model: "stub-embed", Status: 200, MS: 22, Receipt: rcpt(6), BodySha256: ticket.BodySha256([]byte("other"))}}}
	waitFor(t, "uses settled", func() bool {
		h, _ := e.st.HoldByRef("t:" + p.Jti)
		return h.Consumed == 6
	})
	h, _ := e.st.HoldByRef("t:" + p.Jti)
	if h.Captured != 2000 || h.Fee != 300 || h.ChargedUses != 2 || h.Unverified != 3 || h.State != store.HoldHeld || e.balance(store.HomeOwner) != 1700 {
		t.Fatalf("hold %+v home %s", h, e.balance(store.HomeOwner))
	}
	e.st.Flush()
	if en, _, _ := e.st.AuditPage(50, 0, "bob-app", ""); countSource(en, store.SourceUnverified) != 3 || countSource(en, store.SourceDirect) != 3 {
		t.Fatalf("audit %+v", en)
	}
	if m := string(e.do("GET", "/metrics", adminKey, nil).body); !strings.Contains(m, `aigateway_direct_unverified_total{node="tv",model="stub-embed"} 3`) {
		t.Fatal("metrics lack the unverified uses")
	}
	// A resent batch after a reconnect changes nothing.
	out <- protocol.DirectUsage{Type: protocol.TypeDirectUse, Items: []protocol.DirectUsageItem{use(1, 200, 22, rcpt(1))}}
	time.Sleep(100 * time.Millisecond)
	if h2, _ := e.st.HoldByRef("t:" + p.Jti); h2.Captured != 2000 {
		t.Fatalf("resend charged: %+v", h2)
	}
	e.ledgerOK()
	// The unused remainder comes back after the ticket's expiry (60 s) + market.holdGraceSeconds (120 s).
	if h.ExpiresAt.Sub(time.Unix(p.Exp, 0)).Truncate(time.Second) != 120*time.Second {
		t.Fatalf("hold expires %s, ticket %d", h.ExpiresAt, p.Exp)
	}
	if n := e.srv.sweepHolds(time.Now().Add(150 * time.Second)); n != 0 {
		t.Fatalf("expired early: %d", n)
	}
	if n := e.srv.sweepHolds(time.Now().Add(190 * time.Second)); n != 1 {
		t.Fatalf("expire: %d", n)
	}
	if e.balance(bob) != 8000 {
		t.Fatalf("bob after expiry %s", e.balance(bob))
	}
	// A use the node reports after that is recorded and, with a valid receipt, charged afresh from the wallet.
	if _, _, err := v.UseWithReceipt(tok, "stub-embed", rcpt(4), body); err != nil {
		t.Fatal(err)
	}
	out <- protocol.DirectUsage{Type: protocol.TypeDirectUse, Items: []protocol.DirectUsageItem{use(7, 200, 22, rcpt(7))}}
	waitFor(t, "late use settled", func() bool {
		h, _ := e.st.HoldByRef("t:" + p.Jti)
		return h.Consumed == 7
	})
	if h, _ := e.st.HoldByRef("t:" + p.Jti); h.Captured != 3000 || h.ChargedUses != 3 || e.balance(bob) != 7000 || e.balance(store.HomeOwner) != 2550 {
		t.Fatalf("late use: hold %+v bob %s home %s", h, e.balance(bob), e.balance(store.HomeOwner))
	}
	e.ledgerOK()
	if r := e.do("GET", "/v1/earnings", e.key("home-reader", "client", []string{"*"}, 0), nil); !strings.Contains(string(r.body),
		`"node":"tv","model":"stub-embed","requests":3,"gross":0.003,"fee":0.00045,"net":0.00255,"unverified":3`) {
		t.Fatalf("earnings: %s", r.body)
	}
	// With two listed devices near the buyer, still no ticket: the relay runs and is charged.
	e.directNode("tv2", "", fakenode.Options{Direct: &protocol.Direct{Endpoints: []string{"https://192.168.100.4:9443"}, CertSha256: certA,
		Subnets: []string{"192.168.100.0/24"}}})
	e.list("tv2", "stub-embed", 1000, store.VisibilityMarket)
	if r, a := e.route(key, `{"model":"stub-embed","client":{"addrs":["192.168.100.78"]}}`); r.status != 200 || len(directNodes(a)) != 0 {
		t.Fatalf("two listed: %d %s", r.status, r.body)
	}
	if r, a := e.run(key); r.status != 200 || a.Charged != 0.001 || e.balance(bob) != 6000 {
		t.Fatalf("relay run: %d %s balance %s", r.status, r.body, e.balance(bob))
	}
	e.ledgerOK()
}

// legacyPricedTicket issues a priced direct ticket as hubs before the relay-only rule did (route.go used to for
// other accounts' listings in the older market mode): the hold of price × uses, the receipt key, the record.
func (e *env) legacyPricedTicket(buyer int64, k store.Key, node string, l store.Listing, uses int) (string, ticket.Payload, []byte) {
	e.t.Helper()
	priv, kid := e.srv.signer()
	now := time.Now()
	exp := now.Add(ticket.Lifetime)
	pl := ticket.Payload{V: ticket.Version, Kid: kid, Sub: strconv.FormatInt(k.ID, 10), Cn: k.Name, Node: node, Model: l.Model, Ver: "1",
		Jti: ticket.NewJTI(), Iat: now.Unix(), Exp: exp.Unix(), Uses: uses, Price: int64(l.Price), Listing: l.ID}
	if _, err := e.st.Reserve(store.HoldRequest{Ref: "t:" + pl.Jti, Buyer: buyer, KeyID: k.ID, KeyName: k.Name, Model: l.Model,
		Source: store.HoldDirect, Amount: l.Price * credits.Micro(uses), Unit: l.Price, Uses: uses, FeeBps: e.srv.feeBps(),
		ExpiresAt: exp.Add(e.srv.holdGrace()), Seller: l.Owner, Node: node, Listing: l.ID, BasePrice: l.Price, PerSec: l.PerSecond}); err != nil {
		e.t.Fatal(err)
	}
	rpk, seed, err := ticket.NewReceiptKey()
	if err != nil {
		e.t.Fatal(err)
	}
	pl.Rpk = rpk
	tok, err := ticket.Sign(priv, pl)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := e.st.RecordTickets([]store.IssuedTicket{{Jti: pl.Jti, KeyID: k.ID, KeyName: k.Name, Node: node, Model: l.Model, Version: pl.Ver,
		IssuedAt: time.Unix(pl.Iat, 0), ExpiresAt: time.Unix(pl.Exp, 0), Price: pl.Price, Listing: l.ID, Uses: uses, Rpk: rpk}}); err != nil {
		e.t.Fatal(err)
	}
	rk, _ := base64.StdEncoding.DecodeString(seed)
	return tok, pl, rk
}

func TestMarketListingsAPIAndDashboard(t *testing.T) {
	e := newMarketEnv(t, func(c *config.Config) { c.Market.ModelLimits = map[string]config.PriceLimit{"stub-embed": {Max: 0.5}} })
	// Owners and keys through the admin API.
	r := e.do("POST", "/v1/admin/owners", adminKey, []byte(`{"name":"bob"}`))
	if r.status != 201 {
		t.Fatalf("owner: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/v1/admin/owners", adminKey, []byte(`{"name":"bob"}`)); r.status != 409 {
		t.Fatalf("dup owner: %d", r.status)
	}
	var nk struct{ Secret string }
	r = e.do("POST", "/v1/admin/owners/2/keys", adminKey, []byte(`{"name":"bob-tv","kind":"node"}`))
	if r.status != 201 || json.Unmarshal(r.body, &nk) != nil || !strings.Contains(string(r.body), `"owner":2`) {
		t.Fatalf("owner key: %d %s", r.status, r.body)
	}
	e.directNode("bob-tv", nk.Secret, fakenode.Options{Models: []protocol.Model{{ID: "stub-embed", Version: "1", Task: "image-embedding",
		Backend: "tflite-nnapi-npu", State: "loaded"}}})
	e.directNode("tv", "", fakenode.Options{})
	bobClient := e.ownerKey("bob-app", "client", 2)
	bobWriter := e.ownerKey("bob-admin", "client", 2, "*", ScopeListingsWrite)

	// GET: the owner's node × model with a suggestion (no market yet: cost only).
	var lr struct {
		Listings []listingRow
	}
	r = e.do("GET", "/v1/listings", bobClient, nil)
	if r.status != 200 || json.Unmarshal(r.body, &lr) != nil || len(lr.Listings) != 1 {
		t.Fatalf("listings: %d %s", r.status, r.body)
	}
	row := lr.Listings[0]
	if row.Node != "bob-tv" || row.Class != "npu" || row.Listing != nil || row.Visibility != "private" || row.Suggestion.Price == 0 ||
		row.Suggestion.LatencySource != "default" || !strings.Contains(row.Suggestion.Explanation, "suggested") || row.Suggestion.Max != 500000 {
		t.Fatalf("row %+v", row)
	}
	// PUT: the node's own key, a client key with listings:write; not a plain client key, not another node.
	if r := e.do("PUT", "/v1/listings", bobClient, []byte(`{"node":"bob-tv","model":"stub-embed","price":0.001,"visibility":"market"}`)); r.status != 403 {
		t.Fatalf("plain client: %d %s", r.status, r.body)
	}
	if r := e.do("PUT", "/v1/listings", nk.Secret, []byte(`{"node":"tv","model":"stub-embed","price":0.001}`)); r.status != 404 {
		t.Fatalf("another owner's node: %d %s", r.status, r.body)
	}
	if r := e.do("PUT", "/v1/listings", nk.Secret, []byte(`{"node":"bob-tv","model":"stub-embed","price":0.6,"visibility":"market"}`)); r.status != 400 {
		t.Fatalf("over model max: %d %s", r.status, r.body)
	}
	if r := e.do("PUT", "/v1/listings", nk.Secret, []byte(`{"node":"bob-tv","model":"stub-embed","price":0.00001,"visibility":"market"}`)); r.status != 400 {
		t.Fatalf("under min: %d %s", r.status, r.body)
	}
	if r := e.do("PUT", "/v1/listings", nk.Secret, []byte(`{"node":"bob-tv","model":"stub-embed","price":0.0002,"visibility":"market"}`)); r.status != 200 {
		t.Fatalf("node sets price: %d %s", r.status, r.body)
	}
	if r := e.do("PUT", "/v1/listings", bobWriter, []byte(`{"listings":[{"node":"bob-tv","model":"stub-embed","pricePerSecond":0.001}]}`)); r.status != 200 ||
		!strings.Contains(string(r.body), `"price":0.0002,"pricePerSecond":0.001,"enabled":true,"visibility":"market"`) {
		t.Fatalf("writer: %d %s", r.status, r.body)
	}
	// home lists tv too, so bob's suggestion now uses the market median.
	if r := e.do("PUT", "/v1/listings", adminKey, []byte(`{"node":"tv","model":"stub-embed","price":0.0004,"visibility":"market"}`)); r.status != 200 {
		t.Fatalf("admin: %d %s", r.status, r.body)
	}
	r = e.do("GET", "/v1/listings", nk.Secret, nil)
	if !strings.Contains(string(r.body), `"marketMedian":0.0004`) || !strings.Contains(string(r.body), "market median 0.0004 over 1 listing") {
		t.Fatalf("median: %s", r.body)
	}
	// Per-second pricing: the quote includes 2 × the expected latency (default 500 ms) → 0.0002 + 0.001 = 0.0012.
	_ = e.st.Grant(store.HomeOwner, credits.Unit, "g", "")
	hk := e.key("home-app", "client", []string{"*"}, 0)
	// fastest: the hub's ranking (bob-tv first by name), priced at the quote; cheapest: home's own tv, free.
	if _, ra := e.route(hk, `{"model":"stub-embed","preference":"fastest","maxPrice":0.0013}`); len(ra.Candidates) != 1 || ra.Candidates[0].Price.Credits != 0.0012 {
		t.Fatalf("per-second quote: %+v", ra.Candidates)
	}
	if _, ra := e.route(hk, `{"model":"stub-embed","preference":"cheapest"}`); !ra.Candidates[0].Price.Own {
		t.Fatalf("own node not cheapest: %+v", ra.Candidates)
	}
	if _, ra := e.route(hk, `{"model":"stub-embed","preference":"fastest","maxPrice":0.0011}`); !ra.Candidates[0].Price.Own {
		t.Fatalf("maxPrice did not exclude the quote: %+v", ra.Candidates)
	}

	// Fee at runtime.
	if r := e.do("PUT", "/v1/admin/market", adminKey, []byte(`{"feePercent":10}`)); r.status != 200 || !strings.Contains(string(r.body), `"feePercent":10`) ||
		!strings.Contains(string(r.body), `"ledger":"ok"`) {
		t.Fatalf("fee: %d %s", r.status, r.body)
	}
	if r := e.do("PUT", "/v1/admin/market", adminKey, []byte(`{"feePercent":150}`)); r.status != 400 {
		t.Fatalf("bad fee: %d", r.status)
	}
	if r := e.do("GET", "/v1/admin/market", bobClient, nil); r.status != 403 {
		t.Fatalf("client on admin: %d", r.status)
	}

	// Public market: models, prices, classes; no node or owner names.
	r = e.do("GET", "/public/v1/market", "", nil)
	if r.status != 200 || !strings.Contains(string(r.body), `"model":"stub-embed"`) || !strings.Contains(string(r.body), `"listings":2`) ||
		!strings.Contains(string(r.body), `"minPrice":0.0002`) || !strings.Contains(string(r.body), `"maxPrice":0.0004`) ||
		!strings.Contains(string(r.body), `"npu":1`) || strings.Contains(string(r.body), "bob") || strings.Contains(string(r.body), `"tv"`) {
		t.Fatalf("public market: %d %s", r.status, r.body)
	}

	// Dashboard pages.
	b := login(t, e)
	for path, want := range map[string]string{"/admin/prices?owner=2": "bob-tv", "/admin/earnings": "Earnings", "/admin/wallet?owner=2": "Wallet", "/admin/wallet?owner=999": "Wallet",
		"/admin/owners": "bob"} {
		if code, page, _ := b.get(path); code != 200 || !strings.Contains(page, want) {
			t.Fatalf("%s: %d %s", path, code, page)
		}
	}
	_, page, _ := b.get("/admin/prices?owner=2")
	if !strings.Contains(page, "suggested") {
		t.Fatalf("prices page lacks the suggestion")
	}
	form := url.Values{"csrf": {csrfOf(t, page)}, "node": {"bob-tv"}, "model": {"stub-embed"}, "price": {"0.0003"}, "pricePerSecond": {"0"},
		"visibility": {"private"}, "enabled": {"on"}}
	if code, body, _ := b.post("/admin/prices?owner=2", form); code != 303 {
		t.Fatalf("set price: %d %s", code, body)
	}
	ls, _ := e.st.ListingsForOwner(2)
	if len(ls) != 1 || ls[0].Price != 300 || ls[0].Visibility != "private" || ls[0].PerSecond != 0 {
		t.Fatalf("listing after form %+v", ls)
	}
	_, page, _ = b.get("/admin/owners")
	if code, body, _ := b.post("/admin/owners/2/grant", url.Values{"csrf": {csrfOf(t, page)}, "credits": {"2.5"}}); code != 303 {
		t.Fatalf("grant form: %d %s", code, body)
	}
	if e.balance(2) != 2_500_000 {
		t.Fatalf("bob after grant form %s", e.balance(2))
	}
	if code, body, _ := b.post("/admin/owners", url.Values{"csrf": {csrfOf(t, page)}, "name": {"carol"}}); code != 303 {
		t.Fatalf("owner form: %d %s", code, body)
	}
	e.ledgerOK()
}

func countSource(en []store.Entry, src string) int {
	n := 0
	for _, x := range en {
		if x.Source == src {
			n++
		}
	}
	return n
}

// Another owner's private nodes and models stay invisible: model details, node lists (also with nodes:read) and
// the default embedding model.
func TestMarketVisibilityOfNodesAndModels(t *testing.T) {
	e := newMarketEnv(t, nil)
	bob, carol := e.owner("bob"), e.owner("carol")
	e.directNode("home-tv", "", fakenode.Options{}) // home, private
	both := append(fakenode.DefaultModels(), textModel()...)
	e.directNode("carol-pc", e.ownerKey("carol-pc", "node", carol), fakenode.Options{Models: both})
	e.directNode("bob-phone", e.ownerKey("bob-phone", "node", bob), fakenode.Options{Models: textModel()})
	reader := e.ownerKey("bob-reader", "client", bob, "*", ScopeNodesRead)
	plain := e.ownerKey("bob-plain", "client", bob)

	// Nothing listed: bob sees only his own phone and its model.
	if r := e.do("GET", "/v1/models/stub-embed", reader, nil); r.status != 404 || errCode(t, r) != "model_not_found" {
		t.Fatalf("model detail: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/v1/embed", plain, jpegBytes(t)); r.status != 503 {
		t.Fatalf("default embedding model: %d %s", r.status, r.body)
	}
	for _, k := range []string{reader, plain} {
		r := e.do("GET", "/v1/nodes", k, nil)
		if body := string(r.body); r.status != 200 || strings.Contains(body, "home-tv") || strings.Contains(body, "carol-pc") || !strings.Contains(body, "bob-phone") {
			t.Fatalf("nodes before listing: %s", body)
		}
	}
	if r := e.do("GET", "/v1/models/stub-text", plain, nil); r.status != 200 || strings.Contains(string(r.body), "carol-pc") {
		t.Fatalf("own model lists foreign nodes: %s", r.body)
	}

	// carol lists stub-embed on the market (not stub-text): bob sees carol-pc with that model only.
	e.list("carol-pc", "stub-embed", 1000, store.VisibilityMarket)
	r := e.do("GET", "/v1/models/stub-embed", reader, nil)
	if r.status != 200 || !strings.Contains(string(r.body), `"nodes":["`+e.aliasOf("carol-pc")+`"]`) || strings.Contains(string(r.body), "carol") {
		t.Fatalf("listed model: %d %s", r.status, r.body)
	}
	if r := e.do("GET", "/v1/models", plain, nil); strings.Contains(string(r.body), "home-tv") {
		t.Fatalf("models list leaks home-tv: %s", r.body)
	}
	var nl struct {
		Nodes []struct {
			Name   string
			Models []string
		}
	}
	r = e.do("GET", "/v1/nodes", reader, nil)
	if json.Unmarshal(r.body, &nl) != nil || len(nl.Nodes) != 2 {
		t.Fatalf("nodes after listing: %s", r.body)
	}
	for _, n := range nl.Nodes {
		switch n.Name {
		case e.aliasOf("carol-pc"): // another account's device: by its alias only (alias.go)
			if strings.Join(n.Models, ",") != "stub-embed" || strings.Contains(string(r.body), `"stub-text":`) {
				t.Fatalf("carol-pc shows %v: %s", n.Models, r.body)
			}
		case "bob-phone":
		default:
			t.Fatalf("unexpected node %s", n.Name)
		}
	}
	// A paused listing hides the node again; the admin still sees everything.
	l, _ := e.st.ListingsForOwner(carol)
	l[0].Enabled = false
	_, _ = e.st.UpsertListing(l[0])
	if r := e.do("GET", "/v1/nodes", reader, nil); strings.Contains(string(r.body), e.aliasOf("carol-pc")) {
		t.Fatalf("paused listing still visible: %s", r.body)
	}
	if r := e.do("GET", "/v1/nodes", adminKey, nil); !strings.Contains(string(r.body), "home-tv") || !strings.Contains(string(r.body), "carol-pc") {
		t.Fatalf("admin: %s", r.body)
	}
}

// The device class of a suggestion comes from the live backend, else the registry result's backend for that
// device, else the device's accelerators: the TV's NNAPI NPU and the phone's GPU are not priced as CPUs while
// their models are unloaded (no live backend), and the suggestions match the documented examples.
func TestListingsDeviceClass(t *testing.T) {
	e := newMarketEnv(t, nil)
	tvDev := protocol.Device{Manufacturer: "TCL", Model: "Smart TV Pro", SoC: "Mediatek MT9689", Accelerators: []string{"npu", "cpu"}}
	phoneDev := protocol.Device{Manufacturer: "Google", Model: "Pixel 7 Pro", SoC: "Google GS201", Accelerators: []string{"gpu", "npu", "cpu"}}
	p50 := func(v float64) *float64 { return &v }
	for _, r := range []store.Result{
		{Model: "efficientnet-lite4-int8", Version: "1.0.0", Device: store.Device{Name: "TCL Smart TV Pro", Manufacturer: "TCL", Model: "Smart TV Pro",
			SoC: "Mediatek MT9689"}, Backend: "nnapi:mtk-mdla_shim", Status: "works", P50MS: p50(22), Source: "manual", SubmittedBy: "test"},
		{Model: "clip-l14-336", Version: "1", Device: store.Device{Name: "Google Pixel 7 Pro", Manufacturer: "Google", Model: "Pixel 7 Pro",
			SoC: "Google GS201"}, Backend: "litert-gpu", Status: "works", P50MS: p50(1458.4), Source: "manual", SubmittedBy: "test"},
	} {
		if _, err := e.st.AddResult(r); err != nil {
			t.Fatal(err)
		}
	}
	e.directNode("living-room-tv", "", fakenode.Options{Device: tvDev, Models: []protocol.Model{
		{ID: "efficientnet-lite4-int8", Version: "1.0.0", Task: "image-classification", State: "unloaded"},               // no live backend
		{ID: "mobilenet", Version: "1", Task: "image-classification", State: "loaded", Backend: "interpreter-xnnpack"}}}) // live CPU wins
	e.directNode("pixel-7-pro", "", fakenode.Options{Device: phoneDev, Models: []protocol.Model{
		{ID: "clip-l14-336", Version: "1", Task: "image-embedding", State: "unloaded"},
		{ID: "stub-embed", Version: "1", Task: "image-embedding", State: "loaded"}}}) // no backend, no registry: accelerators → gpu
	var lr struct {
		Listings []listingRow
	}
	r := e.do("GET", "/v1/listings", adminKey, nil)
	if r.status != 200 || json.Unmarshal(r.body, &lr) != nil {
		t.Fatalf("listings: %d %s", r.status, r.body)
	}
	want := map[string]struct {
		class string
		price credits.Micro
		src   string
	}{
		"living-room-tv/efficientnet-lite4-int8": {"npu", 132, "registry"}, // 0.022 s × 0.01 × 0.6
		"living-room-tv/mobilenet":               {"cpu", 0, "default"},
		"pixel-7-pro/clip-l14-336":               {"gpu", 14635, "registry"}, // 1.4584 × 0.01 × 1.0 + 5 W energy ≈ 0.0146
		"pixel-7-pro/stub-embed":                 {"gpu", 0, "default"},
	}
	for _, row := range lr.Listings {
		w, ok := want[row.Node+"/"+row.Model]
		if !ok {
			continue
		}
		delete(want, row.Node+"/"+row.Model)
		if row.Class != w.class || row.Suggestion.Class != w.class || row.Suggestion.LatencySource != w.src || (w.price > 0 && row.Suggestion.Price != w.price) {
			t.Fatalf("%s/%s: class %s (suggestion %s), %s, price %s; want %s %s %s", row.Node, row.Model, row.Class, row.Suggestion.Class,
				row.Suggestion.LatencySource, row.Suggestion.Price, w.class, w.src, w.price)
		}
	}
	if len(want) > 0 {
		t.Fatalf("missing rows %v in %s", want, r.body)
	}
	// The public market counts device classes the same way.
	e.list("living-room-tv", "efficientnet-lite4-int8", 150, store.VisibilityMarket)
	e.list("pixel-7-pro", "clip-l14-336", 15000, store.VisibilityMarket)
	if r := e.do("GET", "/public/v1/market", "", nil); !strings.Contains(string(r.body), `"deviceClasses":{"npu":1}`) ||
		!strings.Contains(string(r.body), `"deviceClasses":{"gpu":1}`) {
		t.Fatalf("public market: %s", r.body)
	}
}

// On start the hub sweeps holds left over: expired ones and direct holds reserved under the old 48 h grace.
func TestHoldSweepOnStart(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	bob, _ := st.CreateOwner("bob")
	_ = st.Grant(bob.ID, 1000, "g", "")
	for _, r := range []store.HoldRequest{
		{Ref: "t:expired", ExpiresAt: time.Now().Add(-time.Second)},
		{Ref: "t:legacy", ExpiresAt: time.Now().Add(48 * time.Hour)}, // created "now": young, kept until it is old enough
	} {
		r.Buyer, r.KeyID, r.KeyName, r.Model, r.Source, r.Amount, r.FeeBps, r.Seller = bob.ID, 1, "k", "m", store.HoldDirect, 300, 1500, store.HomeOwner
		if _, err := st.Reserve(r); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.Default()
	cfg.AdminKey, cfg.KeyPepper, cfg.DataDir = adminKey, "p", t.TempDir()
	srv := New(cfg, st, Build{Version: "test"})
	t.Cleanup(func() { srv.Drain(); st.Close() })
	waitFor(t, "expired hold refunded at start", func() bool {
		h, _ := st.HoldByRef("t:expired")
		return h.State == store.HoldRefunded
	})
	if h, _ := st.HoldByRef("t:legacy"); h.State != store.HoldHeld {
		t.Fatalf("young legacy hold %+v", h)
	}
	// Older than a ticket's lifetime + the grace: refunded although its recorded expiry is 48 h away.
	if n := srv.sweepHolds(time.Now().Add(ticket.Lifetime + 121*time.Second)); n != 1 {
		t.Fatalf("legacy sweep %d", n)
	}
	if b, _ := st.Balance(bob.ID); b != 1000 {
		t.Fatalf("bob %s", b)
	}
}
