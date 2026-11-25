// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"kinherd.dev/hub/server/internal/config"
)

// Removed publisher keys (docs/RECIPES.md, *Rotating the publisher key with a trust update*). A key is revoked on
// the hub when the stored trust chain removes it (and no later update adds it back), or when it was in the hub's
// publisher keys (trust.publisherKeys / AIGW_PUBLISHER_KEYS, trust.devKey) at an earlier start and is not any more.
// Packages and recipes signed by a revoked key stay in the store, flagged on the admin pages, but are not offered
// to nodes: their files are not served, the recipes are not pushed, and new uploads signed by it are refused. The
// keys seen at start are recorded in <dataDir>/publisher-keys.json.

type revocations struct {
	mu  sync.RWMutex
	ids map[string]bool
}

type revocationFile struct {
	Trusted []string          `json:"trusted"`
	Revoked map[string]string `json:"revoked,omitempty"` // keyId → when the hub first saw it removed
}

func revocationsPath(cfg config.Config) string {
	return filepath.Join(cfg.DataDir, "publisher-keys.json")
}

// keyRevoked reports whether kid was removed from the hub's publisher keys.
func (s *Server) keyRevoked(kid string) bool {
	if kid == "" {
		return false
	}
	s.pubRevoked.mu.RLock()
	defer s.pubRevoked.mu.RUnlock()
	return s.pubRevoked.ids[strings.ToLower(kid)]
}

// revokedIDs is the revoked set for templates (keyId → true).
func (s *Server) revokedIDs() map[string]bool {
	s.pubRevoked.mu.RLock()
	defer s.pubRevoked.mu.RUnlock()
	out := make(map[string]bool, len(s.pubRevoked.ids))
	for k := range s.pubRevoked.ids {
		out[k] = true
	}
	return out
}

// refreshRevoked recomputes the revoked keys from the configured keys, the last record and the trust chain, and
// saves the record. It returns the keys revoked now that were not before.
func (s *Server) refreshRevoked() []string {
	path := revocationsPath(s.cfg)
	var rec revocationFile
	known := false
	if b, err := os.ReadFile(path); err == nil && json.Unmarshal(b, &rec) == nil {
		known = true
	}
	if rec.Revoked == nil {
		rec.Revoked = map[string]string{}
	}
	now := time.Now().UTC().Format(time.RFC3339)
	cfg := map[string]bool{}
	for _, id := range s.keys.IDs() {
		cfg[id] = true
	}
	if known {
		for _, id := range rec.Trusted {
			if !cfg[id] && rec.Revoked[id] == "" {
				rec.Revoked[id] = now
			}
		}
	}
	// the chain, in serial order: the last mention of a key wins
	chain, _ := s.trustChain()
	sort.Slice(chain, func(i, j int) bool { return chain[i].Serial < chain[j].Serial })
	chainRm, chainAdd := map[string]bool{}, map[string]bool{}
	for _, u := range chain {
		for _, k := range u.Add {
			delete(chainRm, k.KeyID)
			chainAdd[k.KeyID] = true
		}
		for _, id := range u.Remove {
			delete(chainAdd, id)
			chainRm[id] = true
		}
	}
	for id := range chainRm {
		if rec.Revoked[id] == "" {
			rec.Revoked[id] = now
		}
	}
	for id := range cfg {
		if !chainRm[id] {
			delete(rec.Revoked, id)
		}
	}
	for id := range chainAdd {
		delete(rec.Revoked, id)
	}
	rec.Trusted = s.keys.IDs()
	if rec.Trusted == nil {
		rec.Trusted = []string{}
	}
	ids := map[string]bool{}
	for id := range rec.Revoked {
		ids[id] = true
	}
	s.pubRevoked.mu.Lock()
	var fresh []string
	for id := range ids {
		if !s.pubRevoked.ids[id] {
			fresh = append(fresh, id)
		}
	}
	s.pubRevoked.ids = ids
	s.pubRevoked.mu.Unlock()
	sort.Strings(fresh)
	if len(fresh) > 0 {
		slog.Warn("publisher keys removed: their packages and recipes are no longer offered to nodes", "keyIds", strings.Join(fresh, ","))
	}
	if s.cfg.DataDir != "" {
		b, _ := json.MarshalIndent(rec, "", "  ")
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
	return fresh
}
