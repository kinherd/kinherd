// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/sealing"
)

// Test helpers of the credits market: an environment in credits mode, a ledger wrapper around the store's credits
// ledger, sealed nodes per owner and sealed runs.

// marketLedger is a creditLedger for the market's tests: the store's ledger, with freezes and earn caps set by
// the test on top. It records every call.
type marketLedger struct {
	*store.Store
	mu       sync.Mutex
	frozen   map[[2]int64]bool // (owner, node key); node key 0 = every node of the owner
	capped   map[int64]bool    // sellers at an earn cap
	settles  []store.CreditSettlement
	releases []string // reasons
	holds    []store.HoldRequest
	failNext error // SettleHold answers this once
	// sameNet decides the same-network rule; nil: the client and the node are on different networks (every test
	// client and node is on loopback, which the real rule calls one network).
	sameNet func(clientIP, node string) bool
}

// setLedger replaces the credits ledger; safe while background loops run.
func (s *Server) setLedger(l creditLedger) {
	s.ledgerMu.Lock()
	s.ledger = l
	s.ledgerMu.Unlock()
}

func newMarketLedger(st *store.Store) *marketLedger {
	return &marketLedger{Store: st, frozen: map[[2]int64]bool{}, capped: map[int64]bool{}}
}

func (l *marketLedger) Reserve(r store.HoldRequest) (store.Hold, error) {
	h, err := l.Store.Reserve(r)
	if err == nil {
		l.mu.Lock()
		l.holds = append(l.holds, r)
		l.mu.Unlock()
	}
	return h, err
}

func (l *marketLedger) Frozen(owner, nodeKey int64) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.frozen[[2]int64{owner, nodeKey}] || l.frozen[[2]int64{owner, 0}], nil
}

func (l *marketLedger) CanEarn(seller, buyer, nodeKey int64, amount credits.Micro, pol credits.EarnPolicy, now time.Time) (bool, string, error) {
	if f, _ := l.Frozen(seller, nodeKey); f {
		return false, credits.ReleaseFrozen, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.capped[seller] {
		return false, credits.ReleaseEarnCap, nil
	}
	return true, "", nil
}

func (l *marketLedger) SettleHold(ref string, st store.CreditSettlement, pol credits.EarnPolicy, now time.Time) (store.SettleResult, error) {
	l.mu.Lock()
	l.settles = append(l.settles, st)
	fail := l.failNext
	l.failNext = nil
	l.mu.Unlock()
	if fail != nil {
		return store.SettleResult{}, fail
	}
	h, err := l.Store.HoldByRef(ref)
	if err != nil {
		return store.SettleResult{}, err
	}
	if h.State != store.HoldHeld {
		return store.SettleResult{Hold: h}, store.ErrNotHeld
	}
	reason := ""
	switch ok, why, _ := l.CanEarn(st.Seller, h.Buyer, st.NodeKey, st.Price, pol, now); {
	case st.Seller == h.Buyer || st.Seller == 0:
	case !ok:
		reason = why
	}
	if reason != "" {
		h, err := l.ReleaseHold(ref, reason, now)
		return store.SettleResult{Hold: h, Reason: reason}, err
	}
	res, err := l.Store.SettleHold(ref, st, pol, now)
	if err == nil && !res.Settled {
		l.mu.Lock()
		l.releases = append(l.releases, res.Reason)
		l.mu.Unlock()
	}
	return res, err
}

func (l *marketLedger) ReleaseHold(ref, reason string, now time.Time) (store.Hold, error) {
	h, err := l.Store.ReleaseHold(ref, reason, now)
	if err == nil {
		l.mu.Lock()
		l.releases = append(l.releases, reason)
		l.mu.Unlock()
	}
	return h, err
}

func (l *marketLedger) counts() (holds, settles, releases int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.holds), len(l.settles), len(l.releases)
}

// marketCreditsEnv is a hub in credits mode with bounds 1..100 credits and a 15% fee, the market ledger
// fake installed and the example table pushed (stub-embed 1 credit at S).
func marketCreditsEnv(t *testing.T, mut func(*config.Config)) (*env, *marketLedger) {
	t.Helper()
	e := newEnv(t, func(c *config.Config) {
		c.Market.Enabled, c.Market.PriceTable = true, true
		c.Market.MinPrice, c.Market.MaxPrice, c.Market.FeePercent = 1, 100, 15
		if mut != nil {
			mut(c)
		}
	})
	l := installMarketLedger(e)
	e.pushTable(`{"version":"t1","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"welcomeGrant":20,"models":{"stub-embed":1,"big":10}}`)
	return e, l
}

// installMarketLedger puts a marketLedger in e's hub, with the same-network rule decided by its sameNet.
func installMarketLedger(e *env) *marketLedger {
	l := newMarketLedger(e.st)
	e.srv.setLedger(l)
	e.srv.sameNetHook = func(clientIP, node string) bool {
		l.mu.Lock()
		f := l.sameNet
		l.mu.Unlock()
		return f != nil && f(clientIP, node)
	}
	return l
}

func (e *env) pushTable(body string) resp {
	e.t.Helper()
	r := e.do("PUT", "/v1/admin/credits/prices", adminKey, []byte(body))
	if r.status != 200 {
		e.t.Fatalf("push table: %d %s", r.status, r.body)
	}
	return r
}

// sealedNode connects a node of owner that takes sealed runs; it returns the node's job key and its key id.
func (e *env) sealedNode(owner int64, name string, o fakenode.Options) (*ecdh.PrivateKey, int64) {
	e.t.Helper()
	k, tok, err := e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: name, Kind: store.KindNode, Owner: owner})
	if err != nil {
		e.t.Fatal(err)
	}
	job, _ := ecdh.X25519().GenerateKey(nil)
	_, dev, _ := ed25519.GenerateKey(nil)
	o.HubURL, o.Token, o.Name, o.JobKey, o.DeviceKey = e.ts.URL, tok, name, job, dev
	if o.Models == nil {
		o.Models = fakenode.DefaultModels()
	}
	ctx, cancel := context.WithCancel(context.Background())
	e.t.Cleanup(cancel)
	go func() { _ = fakenode.Run(ctx, o) }()
	waitJobKey(e.t, e, name)
	return job, k.ID
}

// share lists node × model on the market (credits mode: no price).
func (e *env) share(node, model string) store.Listing {
	e.t.Helper()
	return e.list(node, model, 0, store.VisibilityMarket)
}

type keyBundle struct {
	Node  string         `json:"node"`
	Price map[string]any `json:"price"`
}

// sealingKeys is GET /v1/sealing/keys for a model: the status and the bundles' nodes and prices.
func (e *env) sealingKeys(key, model string) (int, []keyBundle, resp) {
	e.t.Helper()
	r := e.do("GET", "/v1/sealing/keys?model="+model, key, nil)
	var out struct {
		Keys []keyBundle `json:"keys"`
	}
	_ = json.Unmarshal(r.body, &out)
	return r.status, out.Keys, r
}

// sealedRunTo lists the job keys and then runs, as every client does.
func (e *env) sealedRunTo(key, model, node string, job *ecdh.PrivateKey, n int, hdr ...string) (resp, map[string]any) {
	e.t.Helper()
	e.sealingKeys(key, model)
	return e.sealedRunOnly(key, model, node, job, n, hdr...)
}

// sealedRunOnly seals a body of n bytes (image/jpeg as far as the hub knows) to node's job key and runs it.
func (e *env) sealedRunOnly(key, model, node string, job *ecdh.PrivateKey, n int, hdr ...string) (resp, map[string]any) {
	e.t.Helper()
	body := make([]byte, n)
	for i := range body {
		body[i] = byte(i)
	}
	env, _, err := sealing.SealRequest(job.PublicKey().Bytes(), sealing.Binding{Node: node, Model: model}, "image/jpeg", body, time.Now())
	if err != nil {
		e.t.Fatal(err)
	}
	r := e.do("POST", "/v1/models/"+model+"/run", key, env, append([]string{"Content-Type", sealing.ContentType}, hdr...)...)
	var m map[string]any
	_ = json.Unmarshal(r.body, &m)
	return r, m
}

// envelopeOver is the inner body size whose sealed envelope is just above limit bytes.
func envelopeOver(limit int) int { return limit + 1 }

func (e *env) grant(owner int64, c string) {
	e.t.Helper()
	if r := e.do("POST", fmt.Sprintf("/v1/admin/owners/%d/grant", owner), adminKey, []byte(`{"credits":"`+c+`"}`)); r.status != 200 {
		e.t.Fatalf("grant: %d %s", r.status, r.body)
	}
}

func (e *env) creditsOK() {
	e.t.Helper()
	e.ledgerOK()
	if err := e.srv.led().CreditCheck(); err != nil {
		e.t.Fatal(err)
	}
}

// failingHandler answers every run with status (a node error) without a sealed answer.
func failingHandler(status int, body string) func(*websocket.Conn, protocol.Run) (protocol.Result, bool) {
	return func(*websocket.Conn, protocol.Run) (protocol.Result, bool) {
		return protocol.Result{Status: status, Body: json.RawMessage(body)}, true
	}
}
