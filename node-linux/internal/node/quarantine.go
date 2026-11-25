// SPDX-License-Identifier: Apache-2.0

package node

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/pkg"
)

// Removing a publisher key takes effect at once (docs/MODEL_PACKAGE.md, *When a publisher key is removed*): every
// package signed by a key the node no longer trusts is unloaded, moved to <models>/.quarantine and dropped from
// the models the hub sees; a recipe signed by such a key stops applying. The keys the node trusted are recorded in
// <state>/publisher-keys.json, so a key dropped while the node was stopped (a re-pairing, an edited trust.json, an
// update applied at pairing) is caught at the next start, before any package is loaded.

func (n *Node) revocationsPath() string { return filepath.Join(n.Paths.State, "publisher-keys.json") }

// enforceTrust records the current keyring and quarantines what the removed keys signed. It returns the
// packages it moved.
func (n *Node) enforceTrust() []pkg.Quarantined {
	now := time.Now()
	revoked, err := pkg.UpdateRevocations(n.revocationsPath(), n.Keys, now, config.WriteJSON)
	if err != nil {
		n.Log.Warn("cannot record the trusted publisher keys", "err", err)
	}
	if len(revoked) == 0 {
		return nil
	}
	// loaded packages: out of service first, then off disk
	n.mu.Lock()
	var drop []*slot
	for id, s := range n.slots {
		if kid := claimedKey(s.pkg); revoked[kid] {
			drop = append(drop, s)
			delete(n.slots, id)
		}
	}
	n.mu.Unlock()
	for _, s := range drop {
		n.unload(s)
	}
	root := n.Paths.Models()
	moved, errs := pkg.QuarantineRevoked(root, revoked, "signed by a publisher key this node no longer trusts", now)
	for _, err := range errs {
		n.Log.Error("package signed by a removed publisher key could not be moved to quarantine", "err", err)
	}
	for _, q := range moved {
		n.Log.Warn("package quarantined: its publisher key is no longer trusted", "model", q.ID, "version", q.Version, "keyId", q.KeyID, "dir", q.Dir)
	}
	n.mu.Lock()
	for _, q := range moved {
		delete(n.rejected, q.ID)
	}
	n.mu.Unlock()
	n.dropRevokedRecipe(revoked, moved)
	if (len(drop) > 0 || len(moved) > 0) && n.link != nil {
		n.link.Nudge() // the hub sees the model list without them now
	}
	return moved
}

// claimedKey is the key a loaded package's manifest names: the verified signer, or (for a package loaded unsigned
// because its key was unknown) the keyId in its signature.
func claimedKey(p *pkg.Package) string {
	if p.SignedBy != "" {
		return strings.ToLower(p.SignedBy)
	}
	if s, ok := p.Manifest.Doc["signature"].(map[string]any); ok {
		if kid, ok := s["keyId"].(string); ok {
			return strings.ToLower(kid)
		}
	}
	return ""
}

// unload waits for a running job, closes the model and gives its memory back. Jobs queued on the slot are
// answered "not loaded".
func (n *Node) unload(s *slot) {
	s.sem <- struct{}{}
	s.gone.Store(true)
	if s.model != nil && s.state == "loaded" {
		s.model.Close()
		n.usedMemMB.Add(-int64(s.pkg.Manifest.MemoryMB))
	}
	<-s.sem
	n.Log.Info("model unloaded", "model", s.pkg.Manifest.ID, "version", s.pkg.Manifest.Version)
}

// dropRevokedRecipe: a pending recipe that no longer verifies is dropped, and an applied recipe signed by a removed
// key loses its model tweaks (they are not re-applied at the next start), as do quarantined models.
func (n *Node) dropRevokedRecipe(revoked map[string]bool, moved []pkg.Quarantined) {
	n.mu.Lock()
	if n.pendingRc != nil {
		if _, _, err := n.Keys.VerifyJSON(n.pendingRc); err != nil {
			n.pendingRc = nil
			n.recipeMsg = "pending recipe dropped: " + err.Error()
		}
	}
	n.mu.Unlock()
	st := n.readRecipeState()
	changed := false
	for _, q := range moved {
		if _, ok := st.Models[q.ID]; ok {
			delete(st.Models, q.ID)
			changed = true
		}
	}
	if st.SignedBy != "" && revoked[strings.ToLower(st.SignedBy)] && st.Status != "revoked" {
		st.Status, st.Models, changed = "revoked", nil, true
		st.Notes = fmt.Sprintf("signed by publisher key %s, which this node no longer trusts", st.SignedBy)
		n.Log.Warn("recipe no longer applies: its publisher key is no longer trusted", "id", st.ID, "version", st.Version, "keyId", st.SignedBy)
		n.setRecipeMsg(fmt.Sprintf("%s v%d revoked: %s", st.ID, st.Version, st.Notes))
	}
	if changed {
		n.saveRecipeState(st)
	}
}

// quarantined lists the quarantine for status.json.
func (n *Node) quarantined() []pkg.Quarantined {
	return pkg.ListQuarantine(n.Paths.Models())
}
