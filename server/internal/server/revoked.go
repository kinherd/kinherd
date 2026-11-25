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
	"kinherd.dev/hub/server/internal/signing"
	"kinherd.dev/hub/server/internal/trustupdate"
)

// The hub's effective publisher trust (docs/RECIPES.md, *When a key is removed*): the stored trust chain replayed
// with trustupdate.Apply, in serial order, from the keys ever configured (trust.publisherKeys /
// AIGW_PUBLISHER_KEYS, trust.devKey), so every update counts only when keys trusted at that point signed it, with
// the threshold of that point. From the result, keys that were configured once and are not any more are dropped
// (the configuration is the owner's choice, also over a key the chain adds); keys configured now that the chain
// never removed are trusted. The keys ever configured (keyId → public key) are kept in the store (meta
// "publisher_keys_configured"), next to the chain they qualify.
//
// s.keys holds this set and is what every verifier uses (package and release uploads, recipes), so what an
// untrusted key signed is not served, pushed, matched or accepted; it stays in the store, flagged on the admin
// pages. The replay stops at the first stored update that does not parse or apply: no key it or a later update
// adds counts, the removals of every later update that parses still apply, the admin API and the overview page
// report it, and new updates are refused until it is fixed.
//
// <dataDir>/publisher-keys.json records the last effective set only to log which keys were newly removed.

const metaConfigured = "publisher_keys_configured"

type trustStatus struct {
	mu       sync.RWMutex
	chainErr string            // a stored update that does not parse or apply
	state    trustupdate.State // the replayed chain, keys = the effective set: what the next update is checked against
}

func revocationsPath(dataDir string) string { return filepath.Join(dataDir, "publisher-keys.json") }

// keyRevoked reports whether kid (a signer) is outside the effective trusted set.
func (s *Server) keyRevoked(kid string) bool { return kid != "" && !s.keys.Has(kid) }

// trustChainError is the reason the stored chain is not fully usable, or "".
func (s *Server) trustChainError() string {
	s.trust.mu.RLock()
	defer s.trust.mu.RUnlock()
	return s.trust.chainErr
}

// trustState is the replayed chain with the effective keys (for checking the next update).
func (s *Server) trustState() trustupdate.State {
	s.trust.mu.RLock()
	defer s.trust.mu.RUnlock()
	return s.trust.state
}

type trustRow struct {
	serial int64
	doc    string
}

func toKeys(m map[string]ed25519.PublicKey) []trustupdate.Key {
	out := make([]trustupdate.Key, 0, len(m))
	for _, id := range sortedIDs(m) {
		out = append(out, trustupdate.Key{KeyID: id, PublicKey: signing.EncodePublic(m[id])})
	}
	return out
}

// effectiveTrust replays rows from the ever-configured keys and applies the configuration. It returns the replayed
// state (keys = the effective set) and the reason the replay stopped, if it did.
func effectiveTrust(cfgKeys, everConfigured map[string]ed25519.PublicKey, rows []trustRow) (trustupdate.State, string) {
	sort.Slice(rows, func(i, j int) bool { return rows[i].serial < rows[j].serial })
	base := map[string]ed25519.PublicKey{}
	for id, pub := range everConfigured {
		base[id] = pub
	}
	for id, pub := range cfgKeys {
		base[id] = pub
	}
	st := trustupdate.State{Keys: toKeys(base)}
	chainErr := ""
	removed := map[string]bool{} // by the chain: also after a stop
	for _, r := range rows {
		u, err := trustupdate.Parse([]byte(r.doc))
		if err != nil {
			if chainErr == "" {
				chainErr = fmt.Sprintf("stored trust update %d does not parse (%v)", r.serial, err)
			}
			continue
		}
		if chainErr == "" {
			next, ch, err := trustupdate.Apply(st, u, u.NotBefore) // as of its own time: it was checked when stored
			if err == nil {
				for _, id := range ch.Removed {
					removed[id] = true
				}
				for _, id := range ch.Added {
					delete(removed, id)
				}
				st = next
				continue
			}
			chainErr = fmt.Sprintf("stored trust update %d does not apply (%v)", r.serial, err)
		}
		for _, id := range u.Remove {
			removed[id] = true
		}
	}
	if chainErr != "" {
		chainErr += ": no key it or a later update adds is trusted, their removals still apply"
	}
	eff := map[string]ed25519.PublicKey{}
	for id, pub := range trustupdate.KeyMap(st.Keys) {
		if everConfigured[id] != nil && cfgKeys[id] == nil {
			continue // configured once, removed from the configuration: final until configured again
		}
		eff[id] = pub
	}
	for id, pub := range cfgKeys {
		if !removed[id] {
			eff[id] = pub
		}
	}
	for id := range removed {
		delete(eff, id)
	}
	st.Keys = toKeys(eff)
	return st, chainErr
}

// refreshTrust recomputes the effective set and makes s.keys hold it. It returns the keys newly removed.
func (s *Server) refreshTrust() []string {
	ever := map[string]ed25519.PublicKey{}
	known := true
	if v := s.st.Meta(metaConfigured); v != "" {
		var rec map[string]string
		if err := json.Unmarshal([]byte(v), &rec); err != nil {
			slog.Error("the record of configured publisher keys is unreadable; keys added by trust updates are not trusted", "err", err)
			known = false
		}
		for id, b := range rec {
			if pub, err := signing.ParsePublic(b); err == nil && signing.KeyID(pub) == id {
				ever[id] = pub
			}
		}
	}
	if known {
		changed := false
		for id, pub := range s.cfgKeys {
			if ever[id] == nil {
				ever[id], changed = pub, true
			}
		}
		if changed {
			rec := map[string]string{}
			for id, pub := range ever {
				rec[id] = signing.EncodePublic(pub)
			}
			b, _ := json.Marshal(rec)
			if err := s.st.SetMeta(metaConfigured, string(b)); err != nil {
				slog.Error("cannot record the configured publisher keys; keys added by trust updates are not trusted", "err", err)
				known = false
			}
		}
	}
	stored, err := s.st.TrustUpdates()
	if err != nil { // fail closed: keep what is trusted now (nothing at start)
		slog.Error("loading trust updates failed; publisher trust unchanged", "err", err)
		s.trust.mu.Lock()
		s.trust.chainErr = "the stored trust updates could not be read: " + err.Error()
		s.trust.mu.Unlock()
		return nil
	}
	var rows []trustRow
	for _, r := range stored {
		rows = append(rows, trustRow{serial: r.Serial, doc: r.Doc})
	}
	st, chainErr := effectiveTrust(s.cfgKeys, ever, rows)
	eff := trustupdate.KeyMap(st.Keys)
	if !known { // the history is unknown: no key the chain added counts
		for id := range eff {
			if s.cfgKeys[id] == nil {
				delete(eff, id)
			}
		}
		st.Keys = toKeys(eff)
	}
	if chainErr != "" {
		slog.Error("publisher trust: "+chainErr, "trusted", strings.Join(sortedIDs(eff), ","))
	}
	s.trust.mu.Lock()
	s.trust.chainErr, s.trust.state = chainErr, st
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
