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
	DefaultPerBuyerCache   = 1024            // bundles kept per node connection
	DefaultPerBuyerTimeout = 3 * time.Second // how long a first run waits for the node's answer
	maxBuyerFetches        = 64              // jobKeyFor frames waiting for an answer, per node
	buyerRefresh           = 24 * time.Hour  // ask again when the cached bundle has less than this left
)

// Errors of BuyerJobKey.
var (
	ErrNoPerBuyer    = errors.New("the node does not offer per-buyer job keys")
	ErrBuyerTimeout  = errors.New("the node did not answer the per-buyer job key request in time")
	ErrBuyerBusy     = errors.New("too many per-buyer job key requests waiting for this node")
	ErrBuyerRefused  = errors.New("the node's per-buyer job key was refused")
	errBuyerDetached = errors.New("the node disconnected")
)

// buyerKey is one buyer's proven bundle on one node connection: the current one and the one before it (routable
// until it expires, like a rotated job key).
type buyerKey struct {
	cur, prev *sealing.JobKey
	used      time.Time
}

// buyerFetch is a jobKeyFor waiting for its answer.
type buyerFetch struct {
	nonce string
	done  chan struct{}
	key   *sealing.JobKey
	err   error
	ended bool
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

// BuyerJobKey is node name's proven job key for buyer pseudonym, asked for with a jobKeyFor when the cache has
// none, or none with more than a day left. It waits at most PerBuyerTimeout (and ctx) for the node; a cached key
// that is still valid is returned when the refresh fails.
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
	f := n.buyerFetch[buyer]
	start := f == nil
	if start {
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
	}
	m.mu.Unlock()
	if start {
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
	select {
	case <-f.done:
	case <-ctx.Done():
		if stale != nil {
			return stale, nil
		}
		return nil, ctx.Err()
	}
	if f.key != nil {
		return f.key, nil
	}
	if stale != nil {
		return stale, nil
	}
	return nil, f.err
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

// endFetch completes f once: with a proven key (stored in the node's cache) or an error.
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
		m.storeBuyerKeyLocked(n, buyer, k)
	}
	f.key, f.err = k, err
	close(f.done)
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
			delete(n.buyers, lru)
		}
		bk = &buyerKey{}
		n.buyers[buyer] = bk
	}
	if bk.cur != nil && bk.cur.KID != k.KID && now.Unix() < bk.cur.Exp {
		bk.prev = bk.cur
	}
	bk.cur, bk.used = k, now
}

// buyerJobKey handles a node's answer to a jobKeyFor: the v2 bundle must be valid, signed by a device key that is
// not the node's own nor another buyer's, and proven with the fetch's nonce for this hub and buyer.
func (m *Manager) buyerJobKey(n *Node, a protocol.BuyerJobKey) {
	m.mu.Lock()
	f := n.buyerFetch[a.Buyer]
	m.mu.Unlock()
	if f == nil || (a.Nonce != "" && a.Nonce != f.nonce) {
		slog.Debug("buyerJobKey ignored: no such request", "node", n.Name)
		return
	}
	if a.Error != "" || a.JobKey == nil {
		slog.Warn("node has no per-buyer job key", "node", n.Name, "err", trunc(a.Error, 200))
		m.endFetch(n, a.Buyer, f, nil, fmt.Errorf("%w: %s", ErrBuyerRefused, trunc(a.Error, 200)))
		return
	}
	k := *a.JobKey
	k.Device.Attestation = nil // a per-buyer key carries nothing that could link it to the device
	err := k.Validate(m.Now())
	switch {
	case err != nil:
	case k.V != sealing.V2:
		err = errors.New("not a v2 bundle")
	default:
		err = k.VerifyBuyerProof(m.cfg.HubName, f.nonce, a.Buyer, a.Sig)
	}
	if err == nil {
		err = m.distinctBuyerKey(n, a.Buyer, &k)
	}
	if err != nil {
		slog.Warn("node per-buyer job key refused", "node", n.Name, "kid", trunc(k.KID, 16), "err", err)
		m.endFetch(n, a.Buyer, f, nil, fmt.Errorf("%w: %v", ErrBuyerRefused, err))
		return
	}
	m.endFetch(n, a.Buyer, f, &k, nil)
}

// distinctBuyerKey refuses a per-buyer bundle whose kid or device key is the node's own, another buyer's on this
// node, or any other node's: shared keys would link buyers (or, across nodes, steal traffic).
func (m *Manager) distinctBuyerKey(n *Node, buyer string, k *sealing.JobKey) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	same := func(h *sealing.JobKey) bool { return h != nil && (h.KID == k.KID || h.SameDevice(k)) }
	for name, o := range m.nodes {
		for _, h := range []*sealing.JobKey{o.jobKey, o.jobKeyPrev, o.jobKeyPending} {
			if same(h) {
				return fmt.Errorf("the job key or device key is the own key of node %s", name)
			}
		}
		for b, bk := range o.buyers {
			if o == n && b == buyer {
				if bk.cur != nil && bk.cur.KID != k.KID && !bk.cur.SameDevice(k) {
					return errors.New("the device key changed for this buyer")
				}
				continue
			}
			if same(bk.cur) || same(bk.prev) {
				return errors.New("another buyer's job key or device key")
			}
		}
	}
	return nil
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

// endBuyerFetches fails every pending jobKeyFor of a node that disconnected.
func (m *Manager) endBuyerFetches(n *Node) {
	m.mu.Lock()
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
