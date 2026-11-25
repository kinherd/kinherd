// SPDX-License-Identifier: Apache-2.0

package nodes

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/sealing"
)

const (
	pbA = "aaaaaaaaaaaaaaaaaaaaaaaaaa"
	pbB = "bbbbbbbbbbbbbbbbbbbbbbbbbb"
	pbC = "cccccccccccccccccccccccccc"
)

// buyerTransport is a node link that answers jobKeyFor frames with answer (nil: never).
type buyerTransport struct {
	mu     sync.Mutex
	sent   []protocol.JobKeyFor
	answer func(f protocol.JobKeyFor)
	stuck  bool // writes block until their deadline (a node that does not read its link)
}

func (t *buyerTransport) run(context.Context, string, string, []byte) (Answer, error) {
	return Answer{}, ErrTransport
}
func (t *buyerTransport) close(int, string) {}
func (t *buyerTransport) send(ctx context.Context, b []byte) error {
	t.mu.Lock()
	stuck := t.stuck
	t.mu.Unlock()
	if stuck {
		<-ctx.Done()
		return ctx.Err()
	}
	var f protocol.JobKeyFor
	if err := json.Unmarshal(b, &f); err != nil {
		return err
	}
	t.mu.Lock()
	t.sent = append(t.sent, f)
	a := t.answer
	t.mu.Unlock()
	if a != nil {
		go a(f)
	}
	return nil
}

func (t *buyerTransport) count() int { t.mu.Lock(); defer t.mu.Unlock(); return len(t.sent) }

type pbNode struct {
	m    *Manager
	n    *Node
	t    *buyerTransport
	keys *sealing.BuyerKeys
	dev  ed25519.PrivateKey
}

// newPBNode attaches node "tv" with the per-buyer features, whose link answers like a correct node.
func newPBNode(t *testing.T, m *Manager, features ...string) *pbNode {
	return newPBNodeNamed(t, m, "tv", features...)
}

func newPBNodeNamed(t *testing.T, m *Manager, name string, features ...string) *pbNode {
	t.Helper()
	_, dev, _ := ed25519.GenerateKey(nil)
	keys, err := sealing.NewBuyerKeys(dev.Seed(), m.Now(), m.Now, 0)
	if err != nil {
		t.Fatal(err)
	}
	if features == nil {
		features = []string{protocol.FeatureSealAlias, protocol.FeaturePerBuyerKeys}
	}
	p := &pbNode{m: m, t: &buyerTransport{}, keys: keys, dev: dev}
	p.n = &Node{Name: name, Source: SourceWebSocket, t: p.t, features: features}
	p.t.answer = func(f protocol.JobKeyFor) { m.buyerJobKey(p.n, p.good(f)) }
	m.mu.Lock()
	m.nodes[name] = p.n
	m.mu.Unlock()
	return p
}

func (p *pbNode) good(f protocol.JobKeyFor) protocol.BuyerJobKey {
	jk, _ := p.keys.Bundle(f.Buyer)
	sig, _ := p.keys.Proof("h", f.Nonce, f.Buyer, jk.KID)
	return protocol.BuyerJobKey{Type: protocol.TypeBuyerJobKey, Buyer: f.Buyer, Nonce: f.Nonce, JobKey: jk, Sig: sig}
}

func pbManager() *Manager {
	return NewManager(Config{HubName: "h", MaxInFlight: 2, Offline: time.Hour})
}

func TestBuyerJobKeyFetchCacheAndRouting(t *testing.T) {
	m := pbManager()
	p := newPBNode(t, m)
	ctx := context.Background()
	a, err := m.BuyerJobKey(ctx, "tv", pbA)
	if err != nil || a.V != sealing.V2 {
		t.Fatalf("buyer A: %v %+v", err, a)
	}
	b, err := m.BuyerJobKey(ctx, "tv", pbB)
	if err != nil {
		t.Fatal(err)
	}
	if a.KID == b.KID || a.Fingerprint() == b.Fingerprint() {
		t.Fatal("two buyers got the same key")
	}
	again, _ := m.BuyerJobKey(ctx, "tv", pbA)
	if again.KID != a.KID || p.t.count() != 2 {
		t.Fatalf("cached key not used: %d frames", p.t.count())
	}
	if !m.HoldsBuyerJobKey("tv", pbA, a.KID) || m.HoldsBuyerJobKey("tv", pbB, a.KID) || m.HoldsJobKey("tv", a.KID) {
		t.Fatal("a buyer's kid routes for another buyer or as the node's own key")
	}
	if _, err := m.BuyerJobKey(ctx, "tv", "Bad"); !errors.Is(err, sealing.ErrBadBuyer) {
		t.Fatalf("malformed pseudonym: %v", err)
	}
}

func TestBuyerJobKeyNeedsFeature(t *testing.T) {
	m := pbManager()
	p := newPBNode(t, m, protocol.FeatureSealAlias) // an older node
	if _, err := m.BuyerJobKey(context.Background(), "tv", pbA); !errors.Is(err, ErrNoPerBuyer) || p.t.count() != 0 {
		t.Fatalf("older node: %v, %d frames", err, p.t.count())
	}
	if _, err := m.BuyerJobKey(context.Background(), "nobody", pbA); !errors.Is(err, ErrNoPerBuyer) {
		t.Fatalf("no node: %v", err)
	}
	m2 := pbManager()
	newPBNode(t, m2, protocol.FeaturePerBuyerKeys) // per-buyer keys need seal-alias as well
	if c := m2.Candidates("x"); len(c) != 0 {
		t.Fatal("unexpected candidates")
	}
	m2.mu.Lock()
	pb := m2.nodes["tv"].perBuyer()
	m2.mu.Unlock()
	if pb {
		t.Fatal("per-buyer without seal-alias")
	}
}

func TestBuyerJobKeyCacheBound(t *testing.T) {
	m := pbManager()
	m.PerBuyerCache = 2
	p := newPBNode(t, m)
	ctx := context.Background()
	for _, b := range []string{pbA, pbB, pbC} {
		if _, err := m.BuyerJobKey(ctx, "tv", b); err != nil {
			t.Fatal(err)
		}
	}
	m.mu.Lock()
	n := len(p.n.buyers)
	_, hasA := p.n.buyers[pbA]
	m.mu.Unlock()
	if n != 2 || hasA {
		t.Fatalf("cache holds %d (A kept: %v), want 2 without the least recently used", n, hasA)
	}
	if _, err := m.BuyerJobKey(ctx, "tv", pbA); err != nil || p.t.count() != 4 {
		t.Fatalf("evicted buyer not fetched again: %v, %d frames", err, p.t.count())
	}
}

func TestBuyerJobKeyTimeout(t *testing.T) {
	m := pbManager()
	m.PerBuyerTimeout = 100 * time.Millisecond
	p := newPBNode(t, m)
	lateCh := make(chan protocol.JobKeyFor, 1)
	p.t.mu.Lock()
	p.t.answer = func(f protocol.JobKeyFor) { lateCh <- f }
	p.t.mu.Unlock()
	start := time.Now()
	if _, err := m.BuyerJobKey(context.Background(), "tv", pbA); !errors.Is(err, ErrBuyerTimeout) {
		t.Fatalf("no answer: %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("waited %s", d)
	}
	m.buyerJobKey(p.n, p.good(<-lateCh)) // an answer after the timeout is ignored
	if m.HoldsBuyerJobKey("tv", pbA, "") {
		t.Fatal("late answer stored")
	}
	m.mu.Lock()
	n := len(p.n.buyers) + len(p.n.buyerFetch)
	m.mu.Unlock()
	if n != 0 {
		t.Fatalf("state left after a timeout: %d", n)
	}
}

func TestBuyerJobKeyRefused(t *testing.T) {
	now := time.Now()
	for name, bad := range map[string]func(p *pbNode, f protocol.JobKeyFor) protocol.BuyerJobKey{
		"node's own device key": func(p *pbNode, f protocol.JobKeyFor) protocol.BuyerJobKey {
			job, _ := ecdh.X25519().GenerateKey(nil)
			jk := sealing.SignEd25519V(sealing.V2, job.PublicKey(), p.dev, now, now.Add(8*24*time.Hour))
			sig := base64.StdEncoding.EncodeToString(ed25519.Sign(p.dev, sealing.BuyerProofMessage("h", f.Nonce, f.Buyer, jk.KID)))
			return protocol.BuyerJobKey{Type: protocol.TypeBuyerJobKey, Buyer: f.Buyer, Nonce: f.Nonce, JobKey: jk, Sig: sig}
		},
		"v1 bundle": func(p *pbNode, f protocol.JobKeyFor) protocol.BuyerJobKey {
			_, dev, _ := ed25519.GenerateKey(nil)
			job, _ := ecdh.X25519().GenerateKey(nil)
			jk := sealing.SignEd25519(job.PublicKey(), dev, now, now.Add(8*24*time.Hour))
			sig := base64.StdEncoding.EncodeToString(ed25519.Sign(dev, sealing.BuyerProofMessage("h", f.Nonce, f.Buyer, jk.KID)))
			return protocol.BuyerJobKey{Type: protocol.TypeBuyerJobKey, Buyer: f.Buyer, Nonce: f.Nonce, JobKey: jk, Sig: sig}
		},
		"proof for another buyer": func(p *pbNode, f protocol.JobKeyFor) protocol.BuyerJobKey {
			a := p.good(f)
			a.Sig, _ = p.keys.Proof("h", f.Nonce, pbB, a.JobKey.KID)
			return a
		},
		"proof for another hub": func(p *pbNode, f protocol.JobKeyFor) protocol.BuyerJobKey {
			a := p.good(f)
			a.Sig, _ = p.keys.Proof("other", f.Nonce, f.Buyer, a.JobKey.KID)
			return a
		},
		"error": func(p *pbNode, f protocol.JobKeyFor) protocol.BuyerJobKey {
			return protocol.BuyerJobKey{Type: protocol.TypeBuyerJobKey, Buyer: f.Buyer, Nonce: f.Nonce, Error: "no keys"}
		},
	} {
		m := pbManager()
		p := newPBNode(t, m)
		// the node's own (v1) job key is proven, so the hub knows its device key
		own := sealing.SignEd25519(func() *ecdh.PublicKey { k, _ := ecdh.X25519().GenerateKey(nil); return k.PublicKey() }(), p.dev, now, now.Add(time.Hour))
		m.mu.Lock()
		p.n.jobKey = own
		m.indexLocked(keyOwner{p.n, ""}, own)
		m.mu.Unlock()
		p.t.answer = func(f protocol.JobKeyFor) { m.buyerJobKey(p.n, bad(p, f)) }
		if _, err := m.BuyerJobKey(context.Background(), "tv", pbA); !errors.Is(err, ErrBuyerRefused) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestBuyerJobKeyStripsAttestation(t *testing.T) {
	m := pbManager()
	p := newPBNode(t, m)
	p.t.answer = func(f protocol.JobKeyFor) {
		a := p.good(f)
		a.JobKey.Device.Attestation = []string{"AAAA"}
		m.buyerJobKey(p.n, a)
	}
	k, err := m.BuyerJobKey(context.Background(), "tv", pbA)
	if err != nil || len(k.Device.Attestation) != 0 {
		t.Fatalf("%v %+v", err, k)
	}
}

func TestBuyerJobKeyRefreshKeepsPrevious(t *testing.T) {
	now := time.Now()
	m := pbManager()
	m.now = func() time.Time { return now }
	p := newPBNode(t, m)
	ctx := context.Background()
	first, _ := m.BuyerJobKey(ctx, "tv", pbA)
	now = time.Unix(first.IAT, 0).Add(sealing.BuyerPeriod + time.Hour) // the node's next period; the hub's copy has < 1 day left
	stale, err := m.BuyerJobKey(ctx, "tv", pbA)
	if err != nil || stale.KID != first.KID {
		t.Fatalf("a still valid key is not returned at once while refreshing: %v", err)
	}
	var second *sealing.JobKey
	for i := 0; i < 200; i++ { // the refresh runs in the background
		if second, _ = m.BuyerJobKey(ctx, "tv", pbA); second.KID != first.KID {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if second.KID == first.KID || second.Fingerprint() != first.Fingerprint() || p.t.count() != 2 {
		t.Fatalf("refresh: %d frames", p.t.count())
	}
	if !m.HoldsBuyerJobKey("tv", pbA, first.KID) || !m.HoldsBuyerJobKey("tv", pbA, second.KID) {
		t.Fatal("previous per-buyer key not routable until it expires")
	}
	now = time.Unix(first.Exp, 0)
	if m.HoldsBuyerJobKey("tv", pbA, first.KID) {
		t.Fatal("expired per-buyer key routable")
	}
}

func TestBuyerJobKeyDetachEndsFetch(t *testing.T) {
	m := pbManager()
	m.PerBuyerTimeout = 10 * time.Second
	p := newPBNode(t, m)
	p.t.answer = func(protocol.JobKeyFor) { m.detach(p.n) }
	start := time.Now()
	if _, err := m.BuyerJobKey(context.Background(), "tv", pbA); !errors.Is(err, errBuyerDetached) || time.Since(start) > 5*time.Second {
		t.Fatalf("detach: %v after %s", err, time.Since(start))
	}
}

// After a failed request the same buyer and node are not asked again for a while (no new frame, an immediate error).
func TestBuyerJobKeyNegativeCache(t *testing.T) {
	m := pbManager()
	m.PerBuyerTimeout = 50 * time.Millisecond
	p := newPBNode(t, m)
	p.t.mu.Lock()
	p.t.answer = nil
	p.t.mu.Unlock()
	if _, err := m.BuyerJobKey(context.Background(), "tv", pbA); !errors.Is(err, ErrBuyerTimeout) {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := m.BuyerJobKey(context.Background(), "tv", pbA); !errors.Is(err, ErrBuyerFailed) || time.Since(start) > 20*time.Millisecond || p.t.count() != 1 {
		t.Fatalf("second request: %v after %s, %d frames", err, time.Since(start), p.t.count())
	}
	p.t.mu.Lock()
	p.t.answer = func(f protocol.JobKeyFor) { m.buyerJobKey(p.n, p.good(f)) }
	p.t.mu.Unlock()
	if _, err := m.BuyerJobKey(context.Background(), "tv", pbB); err != nil { // another buyer is asked
		t.Fatal(err)
	}
}

// Only the first answer to a pending request is checked; a second answer, or one with another nonce, is ignored.
func TestBuyerJobKeyOneAnswerPerRequest(t *testing.T) {
	m := pbManager()
	p := newPBNode(t, m)
	done := make(chan struct{})
	p.t.mu.Lock()
	p.t.answer = func(f protocol.JobKeyFor) {
		defer close(done)
		bad := p.good(f)
		bad.Nonce = "b3RoZXI="
		m.buyerJobKey(p.n, bad) // wrong nonce: ignored, the request stays pending
		first := p.good(f)
		m.buyerJobKey(p.n, first)
		again := p.good(f)
		again.JobKey = nil // a second answer saying "error" would fail the request if it were looked at
		again.Error = "late"
		m.buyerJobKey(p.n, again)
	}
	p.t.mu.Unlock()
	if _, err := m.BuyerJobKey(context.Background(), "tv", pbA); err != nil {
		t.Fatal(err)
	}
	<-done
	if !m.HoldsBuyerJobKey("tv", pbA, func() string { k, _ := p.keys.Bundle(pbA); return k.KID }()) {
		t.Fatal("a repeated answer changed the stored key")
	}
}

// The kid and device indexes follow eviction and detach: an evicted buyer's or detached node's keys no longer block
// anyone, and a node's own proven device key can never become a buyer's.
func TestBuyerKeyIndexes(t *testing.T) {
	m := pbManager()
	m.PerBuyerCache = 1
	p := newPBNode(t, m)
	ctx := context.Background()
	a, _ := m.BuyerJobKey(ctx, "tv", pbA)
	if _, err := m.BuyerJobKey(ctx, "tv", pbB); err != nil { // evicts A
		t.Fatal(err)
	}
	m.mu.Lock()
	_, kidA := m.kidIdx[a.KID]
	_, devA := m.devIdx[devKey(a)]
	m.mu.Unlock()
	if kidA || devA {
		t.Fatal("an evicted buyer's keys are still indexed")
	}
	m.detach(p.n)
	m.endBuyerFetches(p.n)
	m.mu.Lock()
	n := len(m.kidIdx) + len(m.devIdx)
	m.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d index entries left after detach", n)
	}
}

// A new key that replaces an expired one takes the old kid out of the index (a buyer back after its key expired).
func TestBuyerKeyIndexExpiredReplaced(t *testing.T) {
	m := pbManager()
	n := &Node{Name: "tv", Source: SourceWebSocket}
	now := m.now().Unix()
	old := &sealing.JobKey{V: sealing.V2, KID: "k-old", Exp: now - 1, Device: sealing.Device{Alg: "ed25519", Pub: "d"}}
	cur := &sealing.JobKey{V: sealing.V2, KID: "k-new", Exp: now + 3600, Device: sealing.Device{Alg: "ed25519", Pub: "d"}}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nodes["tv"] = n
	m.storeBuyerKeyLocked(n, pbA, old)
	m.storeBuyerKeyLocked(n, pbA, cur)
	if _, ok := m.kidIdx["k-old"]; ok {
		t.Fatal("the expired key's kid is still indexed")
	}
	if _, ok := m.kidIdx["k-new"]; !ok {
		t.Fatal("the new key is not indexed")
	}
	if bk := n.buyers[pbA]; bk.prev != nil {
		t.Fatal("an expired key kept as previous")
	}
}

// A node's own (hello and heartbeat) bundle must be v1: v2 bundles are per-buyer answers only.
func TestOwnBundleMustBeV1(t *testing.T) {
	m := pbManager()
	job, _ := ecdh.X25519().GenerateKey(nil)
	_, dev, _ := ed25519.GenerateKey(nil)
	now := time.Now()
	if m.checkJobKey("tv", sealing.SignEd25519V(sealing.V2, job.PublicKey(), dev, now, now.Add(time.Hour))) != nil {
		t.Fatal("a v2 bundle accepted as the node's own")
	}
	if m.checkJobKey("tv", sealing.SignEd25519(job.PublicKey(), dev, now, now.Add(time.Hour))) == nil {
		t.Fatal("v1 refused")
	}
}

// Another node's unproven hello bundle does not block a per-buyer key; only proven keys count.
func TestBuyerKeyIgnoresOthersUnprovenKeys(t *testing.T) {
	m := pbManager()
	p := newPBNode(t, m)
	k, _ := p.keys.Bundle(pbA)
	other := &Node{Name: "other", Source: SourceWebSocket}
	other.jobKeyPending = k // copied, never proven
	m.mu.Lock()
	m.nodes["other"] = other
	m.mu.Unlock()
	if _, err := m.BuyerJobKey(context.Background(), "tv", pbA); err != nil {
		t.Fatalf("blocked by another node's unproven bundle: %v", err)
	}
}

// One seller's nodes that do not read their links never make another seller's responsive node time out or be
// remembered as failed: send slots are per node, and a request that never got a slot is not a miss.
func TestBuyerJobKeyNoCrossNodeStarvation(t *testing.T) {
	m := pbManager()
	m.PerBuyerTimeout = 300 * time.Millisecond
	var stuck []*pbNode
	for i := range 20 {
		p := newPBNodeNamed(t, m, "slow"+strconv.Itoa(i))
		p.t.stuck = true
		stuck = append(stuck, p)
	}
	good := newPBNodeNamed(t, m, "good")
	ctx := context.Background()
	var wg sync.WaitGroup
	for _, p := range stuck {
		for b := range 10 { // many more requests than the node's slots
			wg.Add(1)
			go func(name string, buyer string) { defer wg.Done(); _, _ = m.BuyerJobKey(ctx, name, buyer) }(p.n.Name, strings.Repeat(string(rune('a'+b)), 26))
		}
	}
	time.Sleep(20 * time.Millisecond) // the stuck sends hold their slots now
	start := time.Now()
	if _, err := m.BuyerJobKey(ctx, "good", pbA); err != nil || time.Since(start) > 100*time.Millisecond {
		t.Fatalf("a responsive node was delayed by others: %v after %s", err, time.Since(start))
	}
	wg.Wait()
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(good.n.buyerMiss) != 0 {
		t.Fatal("the responsive node got a miss")
	}
	for _, p := range stuck { // requests that went out and failed are misses; those that only waited for a slot are not
		if n := len(p.n.buyerMiss); n < maxBuyerSends || n > 2*maxBuyerSends {
			t.Fatalf("%s: %d misses of 10 requests, want %d…%d", p.n.Name, n, maxBuyerSends, 2*maxBuyerSends)
		}
	}
}
