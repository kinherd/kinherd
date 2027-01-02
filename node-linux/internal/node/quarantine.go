// SPDX-License-Identifier: Apache-2.0

package node

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/pkg"
)

// Removing a publisher key takes effect at once (docs/MODEL_PACKAGE.md, *When a publisher key is removed*).
//
// Enforcement depends on the keyring alone: a package or recipe whose manifest names a key the node does not trust
// is refused (pkg.Load, Keyring.Verify), a loaded package whose signer leaves the keyring is no longer offered to
// the hub or run (servable), and enforceTrust unloads it. <state>/publisher-keys.json only tells which keys were
// newly removed, so their packages are moved to <models>/.quarantine and reported; when that file is missing or
// corrupt, or a move fails, the package still never loads.

func (n *Node) revocationsPath() string { return filepath.Join(n.Paths.State, "publisher-keys.json") }

// servable reports whether s may serve: loaded, not unloaded, (when signed) signed by a key trusted now, and not
// named by the stored revocation list (revocation.go).
func (n *Node) servable(s *slot) bool {
	return s.state == "loaded" && !s.gone.Load() && (s.pkg.SignedBy == "" || n.Keys.Has(s.pkg.SignedBy)) && !n.revokedPkg(s.pkg)
}

// enforceTrust applies the current keyring: it unloads packages whose signer is no longer trusted, quarantines what
// the newly removed keys signed and stops their recipes. It is serialised with recipe installs (enforceMu).
func (n *Node) enforceTrust() []pkg.Quarantined {
	n.enforceMu.Lock()
	defer n.enforceMu.Unlock()
	return n.enforceTrustLocked()
}

func (n *Node) enforceTrustLocked() []pkg.Quarantined {
	now := time.Now()
	revoked, err := pkg.UpdateRevocations(n.revocationsPath(), n.Keys, now, config.WriteJSON)
	switch {
	case errors.Is(err, pkg.ErrCorruptRecord):
		n.Log.Error("trusted publisher key record unreadable; packages of untrusted keys are refused but not moved to quarantine this time", "err", err)
	case err != nil:
		n.Log.Warn("cannot record the trusted publisher keys", "err", err)
	}
	// loaded packages whose signer is not trusted now: out of service first
	n.mu.Lock()
	var drop []*slot
	for id, s := range n.slots {
		if kid := claimedKey(s.pkg); kid != "" && !n.Keys.Has(kid) {
			drop = append(drop, s)
			delete(n.slots, id)
		}
	}
	n.mu.Unlock()
	for _, s := range drop {
		n.unload(s)
		n.Log.Warn("model unloaded: its publisher key is no longer trusted", "model", s.pkg.Manifest.ID, "keyId", claimedKey(s.pkg))
	}
	root := n.Paths.Models()
	moved, failed := pkg.QuarantineRevoked(root, revoked, "signed by a publisher key this node no longer trusts", now)
	for dir, why := range failed {
		n.Log.Error("package signed by a removed publisher key could not be moved to quarantine; it is not loaded", "dir", dir, "err", why)
	}
	for _, q := range moved {
		n.Log.Warn("package quarantined: its publisher key is no longer trusted", "model", q.ID, "version", q.Version, "keyId", q.KeyID, "dir", q.Dir)
	}
	n.mu.Lock()
	for _, q := range moved {
		delete(n.rejected, q.ID)
		delete(n.quarFailed, q.ID)
	}
	for dir, why := range failed {
		n.quarFailed[dir] = "signed by a removed publisher key; moving it to quarantine failed: " + why
		n.rejected[dir] = n.quarFailed[dir]
	}
	n.mu.Unlock()
	n.dropUntrustedRecipe(moved)
	n.activate() // a config.json entry that one of them stood before
	if len(drop) > 0 || len(moved) > 0 {
		n.nudge() // the hub sees the model list without them now
	}
	return moved
}

// claimedKey is the key a loaded package's manifest names: the verified signer, else the keyId in its signature.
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
// answered "not loaded". A chat package's llama-server ends at once, and a job that runs on it with it.
func (n *Node) unload(s *slot) {
	if s.chat != nil {
		n.unloadChat(s)
	} else {
		s.sem <- struct{}{}
		s.gone.Store(true)
		if s.model != nil && s.state == "loaded" {
			s.model.Close()
			n.usedMemMB.Add(-int64(s.pkg.Manifest.MemoryMB))
		}
		<-s.sem
	}
	n.Log.Info("model unloaded", "model", s.pkg.Manifest.ID, "version", s.pkg.Manifest.Version)
}

// dropUntrustedRecipe: a pending recipe that no longer verifies is dropped; an applied recipe whose signer is not
// trusted now is marked revoked and loses its model tweaks, as do quarantined models. A recipe recorded before the
// signer was kept (no signedBy) loses its tweaks too and is applied again when the hub sends it.
func (n *Node) dropUntrustedRecipe(moved []pkg.Quarantined) {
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
	switch {
	case st.SignedBy != "" && !n.Keys.Has(st.SignedBy) && st.Status != "revoked":
		st.Status, st.Models, changed = "revoked", nil, true
		st.Notes = fmt.Sprintf("signed by publisher key %s, which this node no longer trusts", st.SignedBy)
		n.Log.Warn("recipe no longer applies: its publisher key is no longer trusted", "id", st.ID, "version", st.Version, "keyId", st.SignedBy)
		n.setRecipeMsg(fmt.Sprintf("%s v%d revoked: %s", st.ID, st.Version, st.Notes))
	case st.ID != "" && st.SignedBy == "" && len(st.Models) > 0:
		st.Status, st.Models, changed = "unknown-signer", nil, true
		st.Notes = "recorded before the node kept the recipe's publisher key: its model tweaks are dropped until the hub sends it again"
		n.Log.Warn("recipe tweaks dropped: the recipe's publisher key is unknown", "id", st.ID, "version", st.Version)
	}
	if changed {
		n.saveRecipeState(st)
	}
}

// quarantined lists the quarantine for status.json.
func (n *Node) quarantined() []pkg.Quarantined {
	return pkg.ListQuarantine(n.Paths.Models())
}
