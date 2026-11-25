// SPDX-License-Identifier: Apache-2.0

package server

import (
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"kinherd.dev/hub/server/internal/recipe"
	"kinherd.dev/hub/server/internal/trustupdate"
)

// The hub's effective publisher trust (docs/RECIPES.md, *When a key is removed*): the configured keys
// (trust.publisherKeys / AIGW_PUBLISHER_KEYS, trust.devKey) plus the keys the stored trust chain adds, minus the
// keys it removes, the chain applied in serial order. A key that was configured once and is not any more stays
// untrusted even when the chain adds it (the configuration is the owner's choice); the keys ever configured are
// kept in the store (meta "publisher_keys_configured"), next to the chain they qualify.
//
// s.keys holds this set and is what every verifier uses (package and release uploads, recipes), so what an
// untrusted key signed is not served, pushed, matched or accepted; it stays in the store, flagged on the admin
// pages. A stored chain row that no longer parses fails closed: no key added after it counts, and the removals of
// every row that parses still apply.
//
// <dataDir>/publisher-keys.json records the last effective set only to log which keys were newly removed.

const metaConfigured = "publisher_keys_configured"

type trustStatus struct {
	mu       sync.RWMutex
	chainErr string // a stored update that does not parse
}

func revocationsPath(dataDir string) string { return filepath.Join(dataDir, "publisher-keys.json") }

// keyRevoked reports whether kid (a signer) is outside the effective trusted set.
func (s *Server) keyRevoked(kid string) bool { return kid != "" && !s.keys.Has(kid) }

// trustChainError is the reason the stored chain is not fully readable, or "".
func (s *Server) trustChainError() string {
	s.trust.mu.RLock()
	defer s.trust.mu.RUnlock()
	return s.trust.chainErr
}

// effectiveTrust computes the trusted set from the configured keys, the configuration history and the stored
// chain. It returns the set and the chain error, if any.
func effectiveTrust(cfgKeys map[string]ed25519.PublicKey, everConfigured map[string]bool, rows []trustRow) (map[string]ed25519.PublicKey, string) {
	sort.Slice(rows, func(i, j int) bool { return rows[i].serial < rows[j].serial })
	added := map[string]ed25519.PublicKey{}
	removed := map[string]bool{}
	chainErr := ""
	for _, r := range rows {
		u, err := trustupdate.Parse([]byte(r.doc))
		if err != nil {
			if chainErr == "" {
				chainErr = fmt.Sprintf("stored trust update %d does not parse (%v): keys added from it on are not trusted", r.serial, err)
			}
			continue
		}
		if chainErr == "" {
			for id, pub := range trustupdate.KeyMap(u.Add) {
				added[id] = pub
				delete(removed, id)
			}
		}
		for _, id := range u.Remove {
			removed[id] = true
			delete(added, id)
		}
	}
	out := map[string]ed25519.PublicKey{}
	for id, pub := range cfgKeys {
		out[id] = pub
	}
	for id, pub := range added {
		if everConfigured[id] && cfgKeys[id] == nil {
			continue // configured once, removed from the configuration: final until configured again
		}
		out[id] = pub
	}
	for id := range removed {
		delete(out, id)
	}
	return out, chainErr
}

type trustRow struct {
	serial int64
	doc    string
}

// refreshTrust recomputes the effective set and makes s.keys hold it. It returns the keys newly removed.
func (s *Server) refreshTrust() []string {
	ever := map[string]bool{}
	if v := s.st.Meta(metaConfigured); v != "" {
		var ids []string
		if err := json.Unmarshal([]byte(v), &ids); err != nil {
			slog.Error("the record of configured publisher keys is unreadable; keys added by trust updates are not trusted", "err", err)
			ever = nil // fail closed: no chain-added key counts
		}
		for _, id := range ids {
			if ever != nil {
				ever[id] = true
			}
		}
	}
	if ever != nil {
		changed := false
		for id := range s.cfgKeys {
			if !ever[id] {
				ever[id], changed = true, true
			}
		}
		if changed {
			ids := make([]string, 0, len(ever))
			for id := range ever {
				ids = append(ids, id)
			}
			sort.Strings(ids)
			b, _ := json.Marshal(ids)
			if err := s.st.SetMeta(metaConfigured, string(b)); err != nil {
				slog.Error("cannot record the configured publisher keys; keys added by trust updates are not trusted", "err", err)
				ever = nil
			}
		}
	}
	var rows []trustRow
	stored, err := s.st.TrustUpdates()
	if err != nil { // fail closed: keep what is trusted now (nothing at start)
		slog.Error("loading trust updates failed; publisher trust unchanged", "err", err)
		s.trust.mu.Lock()
		s.trust.chainErr = "the stored trust updates could not be read: " + err.Error()
		s.trust.mu.Unlock()
		return nil
	}
	for _, r := range stored {
		rows = append(rows, trustRow{serial: r.Serial, doc: r.Doc})
	}
	cfg := s.cfgKeys
	if ever == nil { // the history is unknown: treat every chain-added key as removed from the configuration
		ever = map[string]bool{}
		for _, r := range rows {
			if u, err := trustupdate.Parse([]byte(r.doc)); err == nil {
				for _, k := range u.Add {
					ever[k.KeyID] = true
				}
			}
		}
	}
	eff, chainErr := effectiveTrust(cfg, ever, rows)
	if chainErr != "" {
		slog.Error("publisher trust: "+chainErr, "trusted", strings.Join(sortedIDs(eff), ","))
	}
	s.trust.mu.Lock()
	s.trust.chainErr = chainErr
	s.trust.mu.Unlock()
	before := s.keys.Keys()
	s.keys.Set(eff)
	return s.recordTrust(before, eff)
}

func sortedIDs(m map[string]ed25519.PublicKey) []string {
	out := make([]string, 0, len(m))
	for id := range m {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// recordTrust logs the keys that left the trusted set (since the last record, or since before) and saves the set.
func (s *Server) recordTrust(before, eff map[string]ed25519.PublicKey) []string {
	gone := map[string]bool{}
	for id := range before {
		if eff[id] == nil {
			gone[id] = true
		}
	}
	if s.cfg.DataDir != "" {
		path := revocationsPath(s.cfg.DataDir)
		var rec struct {
			Trusted []string `json:"trusted"`
		}
		if b, err := os.ReadFile(path); err == nil {
			if err := json.Unmarshal(b, &rec); err != nil {
				slog.Error("publisher-keys.json is corrupt; kept aside as publisher-keys.json.bad", "err", err)
				_ = os.Rename(path, path+".bad")
				rec.Trusted = nil
			}
		}
		for _, id := range rec.Trusted {
			if eff[id] == nil {
				gone[id] = true
			}
		}
		b, _ := json.MarshalIndent(map[string]any{"trusted": sortedIDs(eff)}, "", "  ")
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err == nil {
			err = os.WriteFile(path+".tmp", append(b, '\n'), 0o640)
			if err == nil {
				err = os.Rename(path+".tmp", path)
			}
			if err != nil {
				slog.Warn("cannot record the publisher keys", "path", path, "err", err)
			}
		}
	}
	var out []string
	for id := range gone {
		out = append(out, id)
	}
	sort.Strings(out)
	if len(out) > 0 {
		slog.Warn("publisher keys removed: their packages, recipes and releases are no longer offered or accepted", "keyIds", strings.Join(out, ","))
	}
	return out
}

// revokedIDs is, for templates, every signer in the package and recipe stores that is not trusted (keyId → true).
func (s *Server) revokedIDs() map[string]bool {
	out := map[string]bool{}
	if s.pkgs != nil {
		if ps, err := s.pkgs.List(); err == nil {
			for _, p := range ps {
				if s.keyRevoked(p.KeyID) {
					out[p.KeyID] = true
				}
			}
		}
	}
	return out
}

// offeredRecipes are the stored recipes signed by a trusted key.
func (s *Server) offeredRecipes() []*recipe.Recipe {
	var out []*recipe.Recipe
	for _, r := range s.recipes() {
		if !s.keyRevoked(r.KeyID()) {
			out = append(out, r)
		}
	}
	return out
}
