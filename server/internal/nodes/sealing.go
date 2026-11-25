// SPDX-License-Identifier: Apache-2.0

package nodes

import (
	"crypto/rand"
	"encoding/base64"
	"log/slog"

	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/sealing"
)

// End-to-end sealing (docs/E2E.md §2). A node's hello bundle stays pending until the node proves it holds the
// bundle's device key: the welcome carries a fresh nonce (sealingNonce), the node answers with a jobKeyProof frame
// (the nonce and kid signed by the device key). Only then is the job key routed to. A bundle whose kid or device
// key another connected node already holds is refused (the first holder keeps it), so a copied bundle cannot take
// over a node's traffic even before proofs. Later bundles in heartbeats (rotations) are accepted when signed by the
// same, proven device key; the previous job key stays routable until it expires.

// checkJobKey validates an advertised job key bundle: an invalid one is logged and ignored, so the node simply
// takes no sealed runs. The hub never sees the private key and never opens envelopes.
func (m *Manager) checkJobKey(node string, k *sealing.JobKey) *sealing.JobKey {
	if k == nil {
		return nil
	}
	if k.V != sealing.V1 { // the node's own key; v2 bundles come only as per-buyer answers (buyerkeys.go)
		slog.Warn("node job key ignored: not a v1 bundle", "node", node, "v", k.V)
		return nil
	}
	if err := k.Validate(m.Now()); err != nil {
		slog.Warn("node job key ignored", "node", node, "kid", trunc(k.KID, 16), "err", err)
		return nil
	}
	c := *k
	if len(c.Device.Attestation) > 8 { // carried through unverified (E2E.md §10); keep it bounded
		c.Device.Attestation = c.Device.Attestation[:8]
	}
	c.Device.Attestation = append([]string(nil), c.Device.Attestation...)
	return &c
}

func newNonce() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return base64.StdEncoding.EncodeToString(b)
}

// offerJobKey records a validated hello bundle as pending and returns the nonce for the welcome ("" when none).
func (n *Node) offerJobKey(k *sealing.JobKey) string {
	if k == nil {
		return ""
	}
	n.jobKeyPending, n.sealNonce = k, newNonce()
	return n.sealNonce
}

// heldByOtherLocked reports whether another connected node holds k's kid or device key. Lock held.
func (m *Manager) heldByOtherLocked(self *Node, k *sealing.JobKey) string {
	for name, o := range m.nodes {
		if o == self || name == self.Name {
			continue
		}
		for _, h := range []*sealing.JobKey{o.jobKey, o.jobKeyPrev} {
			if h != nil && (h.KID == k.KID || h.SameDevice(k)) {
				return name
			}
		}
	}
	return ""
}

// proveJobKey handles a jobKeyProof frame and returns the jobKeyStatus answer for the node.
func (m *Manager) proveJobKey(n *Node, p protocol.JobKeyProof) protocol.JobKeyStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := protocol.JobKeyStatus{Type: protocol.TypeJobKeyStatus, KID: trunc(p.KID, 16), Status: protocol.JobKeyRefused}
	if n.jobKey != nil && n.jobKey.KID == p.KID { // a repeated proof (the node retries): already active
		st.Status = protocol.JobKeyActive
		return st
	}
	k := n.jobKeyPending
	if k == nil || p.KID != k.KID {
		slog.Warn("node job key proof ignored: no such pending job key", "node", n.Name, "kid", trunc(p.KID, 16))
		st.Reason = "no pending job key with this kid"
		return st
	}
	if err := k.VerifyProof(m.cfg.HubName, n.sealNonce, p.Sig); err != nil {
		slog.Warn("node job key proof refused", "node", n.Name, "kid", k.KID, "err", err)
		st.Reason = "the proof does not verify (sign aigw-device-pop-v2 with the welcome's hub and sealingNonce)"
		return st
	}
	if other := m.heldByOtherLocked(n, k); other != "" {
		slog.Warn("node job key refused: another node holds this job key or device key", "node", n.Name, "kid", k.KID, "holder", other)
		st.Reason = "another node holds this job key or device key"
		return st
	}
	if why := m.heldLocked(keyOwner{n, ""}, k); why != "" { // e.g. a per-buyer key handed out before
		slog.Warn("node job key refused", "node", n.Name, "kid", k.KID, "holder", why)
		st.Reason = "another node holds this job key or device key"
		return st
	}
	n.jobKey, n.jobKeyPending, n.sealNonce = k, nil, ""
	m.indexLocked(keyOwner{n, ""}, k)
	slog.Info("node job key active", "node", n.Name, "kid", k.KID, "device", sealing.Short(k.Fingerprint()))
	if m.OnDeviceKey != nil {
		go m.OnDeviceKey(n, *k)
	}
	st.Status = protocol.JobKeyActive
	return st
}

// rotateJobKey handles a bundle in a heartbeat: a new job key from the same, proven device key.
func (m *Manager) rotateJobKey(n *Node, k *sealing.JobKey) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur := n.jobKey
	switch {
	case cur != nil && cur.KID == k.KID:
		return // unchanged (nodes repeat their bundle)
	case cur == nil || !cur.SameDevice(k):
		slog.Warn("node job key in heartbeat ignored: not signed by the node's proven device key", "node", n.Name, "kid", k.KID)
		return
	}
	if other := m.heldByOtherLocked(n, k); other != "" {
		slog.Warn("node job key refused: another node holds this job key", "node", n.Name, "kid", k.KID, "holder", other)
		return
	}
	if why := m.heldLocked(keyOwner{n, ""}, k); why != "" {
		slog.Warn("node job key refused", "node", n.Name, "kid", k.KID, "holder", why)
		return
	}
	m.unindexKidLocked(keyOwner{n, ""}, n.jobKeyPrev)
	n.jobKeyPrev, n.jobKey = cur, k
	m.indexLocked(keyOwner{n, ""}, k)
	slog.Info("node job key rotated", "node", n.Name, "kid", k.KID)
}

// HoldsJobKey reports whether the named node's current or previous job key has this kid and is still valid.
func (m *Manager) HoldsJobKey(name, kid string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := m.nodes[name]
	if n == nil {
		return false
	}
	now := m.now().Unix()
	for _, k := range []*sealing.JobKey{n.jobKey, n.jobKeyPrev} {
		if k != nil && k.KID == kid && now < k.Exp {
			return true
		}
	}
	return false
}

// JobKey is the named node's current, proven job key (nil when it has none or it expired).
func (m *Manager) JobKey(name string) *sealing.JobKey {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := m.nodes[name]
	if n == nil || n.jobKey == nil || m.now().Unix() >= n.jobKey.Exp {
		return nil
	}
	return n.jobKey
}
