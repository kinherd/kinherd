// SPDX-License-Identifier: Apache-2.0

package nodes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/sealing"
)

// Per-buyer job keys (docs/E2E.md §3, "Per-buyer keys"): a node with protocol.FeaturePerBuyerKeys shows each buyer
// pseudonym a job key and device key of its own. The hub asks for one with a jobKeyFor frame the first time a buyer
// needs it, keeps a bounded cache per node connection, and routes a sealed run to it only for that buyer.

// Defaults of the per-buyer cache.
const (
	DefaultPerBuyerCache   = 1024             // bundles kept per node connection
	DefaultPerBuyerTimeout = 3 * time.Second  // how long a first run waits for the node's answer
	maxBuyerFetches        = 64               // jobKeyFor frames waiting for an answer, per node
	maxBuyerSends          = 2                // jobKeyFor frames being written at once, per node (so at most 2 × the nodes.maxNodes setting in all)
	buyerRefresh           = 24 * time.Hour   // ask again when the cached bundle has less than this left
	buyerMissFor           = 30 * time.Second // after a failed request, the same buyer and node are not asked again for this long
)

// Errors of BuyerJobKey.
var (
	ErrNoPerBuyer    = errors.New("the node does not offer per-buyer job keys")
	ErrBuyerTimeout  = errors.New("the node did not answer the per-buyer job key request in time")
	ErrBuyerBusy     = errors.New("too many per-buyer job key requests waiting for this node")
	ErrBuyerRefused  = errors.New("the node's per-buyer job key was refused")
	ErrBuyerFailed   = errors.New("the node's per-buyer job key request failed a moment ago; not asked again yet")
	errBuyerDetached = errors.New("the node disconnected")
	errBuyerNoSlot   = errors.New("the node's earlier per-buyer job key requests are still being written")
)

// buyerKey is one buyer's proven bundle on one node connection: the current one and the one before it (routable
// until it expires, like a rotated job key).
type buyerKey struct {
	cur, prev *sealing.JobKey
	used      time.Time
}

// buyerFetch is a jobKeyFor waiting for its answer.
type buyerFetch struct {
	nonce    string
	done     chan struct{}
	key      *sealing.JobKey
	err      error
	answered bool // an answer is being checked: any further answer is ignored
	ended    bool
}

// keyOwner is who holds a proven kid or device key: a node's own job key (buyer "") or its key for one buyer.
type keyOwner struct {
	n     *Node
	buyer string
}

func devKey(k *sealing.JobKey) string { return k.Device.Alg + " " + k.Device.Pub }

// liveLocked: the owner's node is still the registered node of its name (entries of a replaced or detached node
// are stale and free).
func (m *Manager) liveLocked(o keyOwner) bool { return o.n != nil && m.nodes[o.n.Name] == o.n }

// indexLocked records k's kid and device key as held by o.
func (m *Manager) indexLocked(o keyOwner, k *sealing.JobKey) {
	if k == nil {
		return
	}
	m.kidIdx[k.KID] = o
	m.devIdx[devKey(k)] = o
}

func (m *Manager) unindexKidLocked(o keyOwner, k *sealing.JobKey) {
	if k != nil && m.kidIdx[k.KID] == o {
		delete(m.kidIdx, k.KID)
	}
}

func (m *Manager) unindexLocked(o keyOwner, k *sealing.JobKey) {
	if k == nil {
		return
	}
	m.unindexKidLocked(o, k)
	if m.devIdx[devKey(k)] == o {
		delete(m.devIdx, devKey(k))
	}
}

// heldLocked names the live owner other than o that holds k's kid or device key, or "".
func (m *Manager) heldLocked(o keyOwner, k *sealing.JobKey) string {
	for _, h := range []keyOwner{m.kidIdx[k.KID], m.devIdx[devKey(k)]} {
		if h.n != nil && h != o && m.liveLocked(h) {
			if h.buyer == "" {
				return "the own key of node " + h.n.Name
			}
			return "a per-buyer key of node " + h.n.Name
		}
	}
	return ""
}

// unindexNodeLocked forgets every key n holds (it disconnected or was replaced).
func (m *Manager) unindexNodeLocked(n *Node) {
	own := keyOwner{n, ""}
	m.unindexLocked(own, n.jobKey)
	m.unindexLocked(own, n.jobKeyPrev)
	for b, bk := range n.buyers {
		o := keyOwner{n, b}
		m.unindexLocked(o, bk.cur)
		m.unindexLocked(o, bk.prev)
	}
}

func (m *Manager) perBuyerCache() int {
	if m.PerBuyerCache > 0 {
		return m.PerBuyerCache
	}
	return DefaultPerBuyerCache
}

func (m *Manager) perBuyerTimeout() time.Duration {
	if m.PerBuyerTimeout > 0 {
		return m.PerBuyerTimeout
	}
	return DefaultPerBuyerTimeout
}

// PerBuyerWait is the effective wait for a node's per-buyer answer (callers bound a fan-out with it).
func (m *Manager) PerBuyerWait() time.Duration { return m.perBuyerTimeout() }

// BuyerJobKey is node name's proven job key for buyer pseudonym, asked for with a jobKeyFor when the cache has
// none. A cached key with less than a day left is returned at once and refreshed in the background. A first fetch
// waits at most PerBuyerTimeout (and ctx); after a failed one the same buyer and node are not asked again for
// buyerMissFor (ErrBuyerFailed).
func (m *Manager) BuyerJobKey(ctx context.Context, name, buyer string) (*sealing.JobKey, error) {
	if !sealing.ValidBuyer(buyer) {
		return nil, sealing.ErrBadBuyer
	}
	m.mu.Lock()
	n := m.nodes[name]
	ws, _ := nodeWS(n)
	if n == nil || ws == nil || !n.HasFeature(protocol.FeaturePerBuyerKeys) {
		m.mu.Unlock()
		return nil, ErrNoPerBuyer
	}
	now := m.now()
	var stale *sealing.JobKey
	if bk := n.buyers[buyer]; bk != nil && bk.cur != nil && now.Unix() < bk.cur.Exp {
		bk.used = now
		if now.Add(buyerRefresh).Unix() < bk.cur.Exp {
			k := bk.cur
			m.mu.Unlock()
			return k, nil
		}
		stale = bk.cur
	}
	if until, ok := n.buyerMiss[buyer]; ok {
		if now.Before(until) {
			m.mu.Unlock()
			if stale != nil {
				return stale, nil
			}
			return nil, ErrBuyerFailed
		}
		delete(n.buyerMiss, buyer)
	}
	f := n.buyerFetch[buyer]
	if f == nil {
		if len(n.buyerFetch) >= maxBuyerFetches {
			m.mu.Unlock()
			if stale != nil {
				return stale, nil
			}
			return nil, ErrBuyerBusy
		}
		if n.buyerFetch == nil {
			n.buyerFetch = map[string]*buyerFetch{}
		}
		f = &buyerFetch{nonce: newNonce(), done: make(chan struct{})}
		n.buyerFetch[buyer] = f
		go m.sendFetch(n, ws, buyer, f)
	}
	m.mu.Unlock()
	if stale != nil {
		return stale, nil // still valid: the refresh runs in the background
	}
	select {
	case <-f.done:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if f.key != nil {
		return f.key, nil
	}
	return nil, f.err
}

// sendFetch writes the jobKeyFor, at most maxBuyerSends at once per node: a node that does not read its link only
// delays its own requests, never another node's. The answer timeout starts once the frame has a slot; a request that
// never got one fails without being remembered as the node's failure (errBuyerNoSlot).
func (m *Manager) sendFetch(n *Node, ws frameSender, buyer string, f *buyerFetch) {
	m.mu.Lock()
	if n.sendSlots == nil {
		n.sendSlots = make(chan struct{}, maxBuyerSends)
	}
	slots := n.sendSlots
	m.mu.Unlock()
	wait := time.NewTimer(m.perBuyerTimeout())
	select {
	case slots <- struct{}{}:
		wait.Stop()
	case <-f.done:
		wait.Stop()
		return
	case <-wait.C:
		m.endFetch(n, buyer, f, nil, errBuyerNoSlot)
		return
	}
	defer func() { <-slots }()
	t := time.AfterFunc(m.perBuyerTimeout(), func() { m.endFetch(n, buyer, f, nil, ErrBuyerTimeout) })
	go func() { <-f.done; t.Stop() }()
	frame, _ := json.Marshal(protocol.JobKeyFor{Type: protocol.TypeJobKeyFor, Buyer: buyer, Nonce: f.nonce})
	sctx, cancel := context.WithTimeout(context.Background(), m.perBuyerTimeout())
	err := ws.send(sctx, frame)
	cancel()
	if err != nil {
		m.endFetch(n, buyer, f, nil, fmt.Errorf("%w: %v", ErrTransport, err))
	}
}

// frameSender is a transport that can send a frame other than run (wsSession).
type frameSender interface {
	send(ctx context.Context, b []byte) error
}

func nodeWS(n *Node) (frameSender, bool) {
	if n == nil {
		return nil, false
	}
	ws, ok := n.t.(frameSender)
	return ws, ok
}

// endFetch completes f once: with a proven key (checked against the indexes, then stored and indexed) or an error
// (remembered for buyerMissFor).
func (m *Manager) endFetch(n *Node, buyer string, f *buyerFetch, k *sealing.JobKey, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if f.ended {
		return
	}
	f.ended = true
	if n.buyerFetch[buyer] == f {
		delete(n.buyerFetch, buyer)
	}
	if k != nil {
		if why := m.distinctLocked(n, buyer, k); why != "" {
			slog.Warn("node per-buyer job key refused", "node", n.Name, "kid", trunc(k.KID, 16), "err", why)
			k, err = nil, fmt.Errorf("%w: %s", ErrBuyerRefused, why)
		}
	}
	if k != nil {
		m.storeBuyerKeyLocked(n, buyer, k)
	} else if !errors.Is(err, errBuyerDetached) && !errors.Is(err, errBuyerNoSlot) {
		m.missLocked(n, buyer) // the node's own failure: a timeout or a refusal after its frame went out
	}
	f.key, f.err = k, err
	close(f.done)
}

// missLocked remembers a failed request for buyerMissFor, keeping at most perBuyerCache entries per node.
func (m *Manager) missLocked(n *Node, buyer string) {
	now := m.now()
	if n.buyerMiss == nil {
		n.buyerMiss = map[string]time.Time{}
	}
	if len(n.buyerMiss) >= m.perBuyerCache() {
		for b, until := range n.buyerMiss {
			if !now.Before(until) {
				delete(n.buyerMiss, b)
			}
		}
		for b := range n.buyerMiss { // still full: forget one
			if len(n.buyerMiss) < m.perBuyerCache() {
				break
			}
			delete(n.buyerMiss, b)
		}
	}
	n.buyerMiss[buyer] = now.Add(buyerMissFor)
}

// distinctLocked says why k cannot be buyer's key on n ("" when it can): its kid or device key is held by another
// live owner (the node's own proven key, another buyer's key on this node, or any key of another node), it is the
// device key of the node's own unproven hello bundle, or it is not the device key this buyer already has.
func (m *Manager) distinctLocked(n *Node, buyer string, k *sealing.JobKey) string {
	if why := m.heldLocked(keyOwner{n, buyer}, k); why != "" {
		return "the job key or device key is " + why
	}
	if p := n.jobKeyPending; p != nil && (p.KID == k.KID || p.SameDevice(k)) {
		return "the job key or device key is the node's own"
	}
	if bk := n.buyers[buyer]; bk != nil && bk.cur != nil && !bk.cur.SameDevice(k) {
		return "the device key changed for this buyer"
	}
	return ""
}

func (m *Manager) storeBuyerKeyLocked(n *Node, buyer string, k *sealing.JobKey) {
	now := m.now()
	if n.buyers == nil {
		n.buyers = map[string]*buyerKey{}
	}
	bk := n.buyers[buyer]
	if bk == nil {
		if len(n.buyers) >= m.perBuyerCache() {
			var lru string
			var oldest time.Time
			for b, e := range n.buyers {
				if e.cur == nil || now.Unix() >= e.cur.Exp { // expired: drop at once
					lru = b
					break
				}
				if lru == "" || e.used.Before(oldest) {
					lru, oldest = b, e.used
				}
			}
			if e := n.buyers[lru]; e != nil {
				o := keyOwner{n, lru}
				m.unindexLocked(o, e.cur)
				m.unindexLocked(o, e.prev)
			}
			delete(n.buyers, lru)
		}
		bk = &buyerKey{}
		n.buyers[buyer] = bk
	}
	o := keyOwner{n, buyer}
	if bk.cur != nil && bk.cur.KID != k.KID {
		m.unindexKidLocked(o, bk.prev)
		if now.Unix() < bk.cur.Exp {
			bk.prev = bk.cur
		} else { // expired: neither it nor the previous key is kept, and their kids leave the index
			m.unindexKidLocked(o, bk.cur)
			bk.prev = nil
		}
	}
	bk.cur, bk.used = k, now
	m.indexLocked(o, k)
}

// buyerJobKey handles a node's answer to a jobKeyFor, in the read loop: only the first answer to a pending request
// with its nonce is checked (a v2 bundle, valid, proven for this hub, nonce and buyer); others are ignored.
func (m *Manager) buyerJobKey(n *Node, a protocol.BuyerJobKey) {
	m.mu.Lock()
	f := n.buyerFetch[a.Buyer]
	if f == nil || f.ended || f.answered || (a.Nonce != "" && a.Nonce != f.nonce) {
		m.mu.Unlock()
		slog.Debug("buyerJobKey ignored: no such request", "node", n.Name)
		return
	}
	f.answered = true
	now := m.now()
	m.mu.Unlock()
	if a.Error != "" || a.JobKey == nil {
		slog.Warn("node has no per-buyer job key", "node", n.Name, "err", trunc(a.Error, 200))
		m.endFetch(n, a.Buyer, f, nil, fmt.Errorf("%w: %s", ErrBuyerRefused, trunc(a.Error, 200)))
		return
	}
	k := *a.JobKey
	k.Device.Attestation = nil // a per-buyer key carries nothing that could link it to the device
	err := k.Validate(now)
	switch {
	case err != nil:
	case k.V != sealing.V2:
		err = errors.New("not a v2 bundle")
	default:
		err = k.VerifyBuyerProof(m.cfg.HubName, f.nonce, a.Buyer, a.Sig)
	}
	if err != nil {
		slog.Warn("node per-buyer job key refused", "node", n.Name, "kid", trunc(k.KID, 16), "err", err)
		m.endFetch(n, a.Buyer, f, nil, fmt.Errorf("%w: %v", ErrBuyerRefused, err))
		return
	}
	m.endFetch(n, a.Buyer, f, &k, nil)
}

// HoldsBuyerJobKey reports whether node name has a proven, unexpired job key with kid for buyer (current or
// previous).
func (m *Manager) HoldsBuyerJobKey(name, buyer, kid string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := m.nodes[name]
	if n == nil || n.buyers[buyer] == nil {
		return false
	}
	now := m.now().Unix()
	bk := n.buyers[buyer]
	for _, k := range []*sealing.JobKey{bk.cur, bk.prev} {
		if k != nil && k.KID == kid && now < k.Exp {
			return true
		}
	}
	return false
}

// endBuyerFetches fails every pending jobKeyFor of a node that disconnected and forgets the keys it held.
func (m *Manager) endBuyerFetches(n *Node) {
	m.mu.Lock()
	m.unindexNodeLocked(n)
	fs := make(map[string]*buyerFetch, len(n.buyerFetch))
	for b, f := range n.buyerFetch {
		fs[b] = f
	}
	m.mu.Unlock()
	for b, f := range fs {
		m.endFetch(n, b, f, nil, errBuyerDetached)
	}
}

type sealBuyerKey struct{}

type sealBuyer struct{ buyer, alias string }

// WithSealBuyer marks the sealed runs made with ctx as sealed to buyer pseudonym's per-buyer job key and bound to
// alias (protocol.Run Buyer and Alias, sent only to nodes with protocol.FeaturePerBuyerKeys).
func WithSealBuyer(ctx context.Context, buyer, alias string) context.Context {
	return context.WithValue(ctx, sealBuyerKey{}, sealBuyer{buyer, alias})
}

func sealBuyerOf(ctx context.Context) (buyer, alias string) {
	v, _ := ctx.Value(sealBuyerKey{}).(sealBuyer)
	return v.buyer, v.alias
}

// NodePerBuyer reports whether node name is connected, and whether it offers per-buyer job keys.
func (m *Manager) NodePerBuyer(name string) (perBuyer, connected bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := m.nodes[name]
	if n == nil {
		return false, false
	}
	return n.perBuyer(), true
}
