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
	"time"

	"kinherd.dev/hub/server/internal/packages"
	"kinherd.dev/hub/server/internal/recipe"
	"kinherd.dev/hub/server/internal/signing"
	"kinherd.dev/hub/server/internal/trustupdate"
)

// The hub's effective publisher trust (docs/RECIPES.md, *The hub's trusted keys*): the stored trust chain replayed
// with trustupdate.Apply, in serial order, from the keys configured now (trust.publisherKeys /
// AIGW_PUBLISHER_KEYS, trust.devKey), so an update counts only if keys trusted at that point signed it, with the
// threshold of that point, and only from its notBefore on. The chain's root keys must stay configured.
//
// The record of keys ever configured (meta "publisher_keys_configured", written at first start) only subtracts: a
// key that was configured once and is not any more stays untrusted even if the chain adds it. It never adds or
// signs. When the record is missing while the chain has rows, or cannot be read, no key the chain added is trusted.
//
// s.keys holds this set and is what every verifier uses (package and release uploads, recipes), and what package
// downloads, release serving, recipe pushes and matches use too. What a key outside it signed stays in the store,
// flagged on the admin pages. The replay stops at the first stored update that does not parse or apply: nothing it
// or a later update adds counts, and a later update's removals apply only if it is validly signed against the state
// at the stop. Every such problem is logged and reported (GET /v1/admin/trust "chainError", the overview page), and
// new updates are refused until POST /v1/admin/trust/repair removes the damaged rows.
//
// <dataDir>/publisher-keys.json records the last effective set only to log which keys were newly removed.

const metaConfigured = "publisher_keys_configured"

type trustStatus struct {
	mu       sync.RWMutex
	chainErr string            // what is wrong with the chain or the record (fail closed)
	broken   bool              // the replay stopped: no update can follow
	stopAt   int64             // the serial where it stopped (0: it did not)
	recLost  bool              // the record of configured keys is missing or unreadable
	full     trustupdate.State // every stored update applied: what the next upload must follow
	timer    *time.Timer       // refresh when a stored update's notBefore arrives
}

func revocationsPath(dataDir string) string { return filepath.Join(dataDir, "publisher-keys.json") }

// keyRevoked reports whether kid (a signer) is outside the effective trusted set. "" (no signer) is untrusted too.
func (s *Server) keyRevoked(kid string) bool { return !s.keys.Has(kid) }

// trustChainError is what is wrong with the stored chain or the record of configured keys, or "".
func (s *Server) trustChainError() string {
	s.trust.mu.RLock()
	defer s.trust.mu.RUnlock()
	return s.trust.chainErr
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

// replay is the stored chain applied from the configured keys.
type replay struct {
	eff     map[string]ed25519.PublicKey // trusted now (before the record subtracts)
	full    trustupdate.State            // every update applied, also those not due yet
	added   map[string]bool              // keys the chain added (and did not remove again)
	stop    string                       // why the replay stopped, "" when it did not
	stopAt  int64                        // the serial where it stopped
	ignored []int64                      // later updates whose removals could not be verified either
	nextDue time.Time                    // the earliest notBefore still ahead
}

func replayChain(cfgKeys map[string]ed25519.PublicKey, rows []trustRow, now time.Time) replay {
	sort.Slice(rows, func(i, j int) bool { return rows[i].serial < rows[j].serial })
	st := trustupdate.State{Keys: toKeys(cfgKeys)}
	rp := replay{full: st, added: map[string]bool{}}
	effState, pending := st, false
	removedLater := map[string]bool{}
	for _, r := range rows {
		u, err := trustupdate.Parse([]byte(r.doc))
		if rp.stop == "" {
			if err == nil {
				var next trustupdate.State
				var ch trustupdate.Change
				next, ch, err = trustupdate.Apply(rp.full, u, u.NotBefore) // as of its own time: it was checked when stored
				if err == nil {
					rp.full = next
					for _, id := range ch.Added {
						rp.added[id] = true
					}
					for _, id := range ch.Removed {
						delete(rp.added, id)
					}
					if !pending && !now.Add(trustupdate.ClockSkew).Before(u.NotBefore) {
						effState = next
					} else { // not due yet: neither it nor anything after it applies now
						pending = true
						if rp.nextDue.IsZero() || u.NotBefore.Before(rp.nextDue) {
							rp.nextDue = u.NotBefore
						}
					}
					continue
				}
				rp.stop, rp.stopAt = fmt.Sprintf("stored trust update %d does not apply (%v)", r.serial, err), r.serial
			} else {
				rp.stop, rp.stopAt = fmt.Sprintf("stored trust update %d does not parse (%v)", r.serial, err), r.serial
			}
			continue
		}
		// after the stop: removals count only when validly signed against the state at the stop
		if err == nil {
			if signers, serr := u.Signers(trustupdate.KeyMap(rp.full.Keys)); serr == nil && len(signers) >= max(rp.full.Threshold, 1) {
				for _, id := range u.Remove {
					removedLater[id] = true
				}
				continue
			}
		}
		rp.ignored = append(rp.ignored, r.serial)
	}
	rp.eff = trustupdate.KeyMap(effState.Keys)
	for id := range removedLater {
		delete(rp.eff, id)
	}
	return rp
}

// configuredRecord reads (or, at first start, writes) the keys ever configured. ok is false when the record is
// lost or unreadable while the chain has rows: then no chain-added key may be trusted.
func (s *Server) configuredRecord(haveRows bool) (ever map[string]bool, ok bool, problem string) {
	ever = map[string]bool{}
	v, found, err := s.st.LookupMeta(metaConfigured)
	var rec struct {
		V          int      `json:"v"`
		Configured []string `json:"configured"`
	}
	switch {
	case err != nil:
		return nil, false, "the record of configured publisher keys cannot be read (" + err.Error() + "): keys added by trust updates are not trusted"
	case !found && haveRows:
		return nil, false, "the record of configured publisher keys is missing while the trust chain has updates: keys added by trust updates are not trusted (POST /v1/admin/trust/repair with resetConfiguredRecord to start a new one)"
	case found:
		if err := json.Unmarshal([]byte(v), &rec); err != nil || rec.V != 1 {
			return nil, false, "the record of configured publisher keys is unreadable: keys added by trust updates are not trusted"
		}
	}
	for _, id := range rec.Configured {
		ever[id] = true
	}
	changed := !found
	for id := range s.cfgKeys {
		if !ever[id] {
			ever[id], changed = true, true
		}
	}
	if changed {
		if err := s.writeConfiguredRecord(ever); err != nil {
			return nil, false, "cannot write the record of configured publisher keys (" + err.Error() + "): keys added by trust updates are not trusted"
		}
	}
	return ever, true, ""
}

func (s *Server) writeConfiguredRecord(ever map[string]bool) error {
	ids := make([]string, 0, len(ever))
	for id := range ever {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	b, _ := json.Marshal(map[string]any{"v": 1, "configured": ids})
	return s.st.SetMeta(metaConfigured, string(b))
}

// refreshTrust recomputes the effective set and makes s.keys hold it. It returns the keys newly removed.
func (s *Server) refreshTrust() []string {
	s.trustMu.Lock()
	defer s.trustMu.Unlock()
	stored, err := s.st.TrustUpdates()
	if err != nil { // fail closed: keep what is trusted now (nothing at start)
		slog.Error("loading trust updates failed; publisher trust unchanged", "err", err)
		s.trust.mu.Lock()
		s.trust.chainErr, s.trust.broken = "the stored trust updates could not be read: "+err.Error(), true
		s.trust.mu.Unlock()
		return nil
	}
	var rows []trustRow
	for _, r := range stored {
		rows = append(rows, trustRow{serial: r.Serial, doc: r.Doc})
	}
	now := time.Now()
	rp := replayChain(s.cfgKeys, rows, now)
	ever, recOK, recProblem := s.configuredRecord(len(rows) > 0)
	drop := func(m map[string]ed25519.PublicKey) map[string]ed25519.PublicKey {
		for id := range m {
			switch {
			case s.cfgKeys[id] != nil:
			case !recOK: // the record is lost: only configured keys
				delete(m, id)
			case ever[id]: // configured once, removed from the configuration: final until configured again
				delete(m, id)
			}
		}
		return m
	}
	eff := drop(rp.eff)
	rp.full.Keys = toKeys(drop(trustupdate.KeyMap(rp.full.Keys)))
	var problems []string
	if rp.stop != "" {
		problems = append(problems, rp.stop+": no key it or a later update adds is trusted")
	}
	if len(rp.ignored) > 0 {
		problems = append(problems, fmt.Sprintf("the removals of updates %v could not be verified against the state where the chain stopped and are ignored", rp.ignored))
	}
	if recProblem != "" {
		problems = append(problems, recProblem)
	}
	chainErr := strings.Join(problems, "; ")
	if chainErr != "" {
		slog.Error("publisher trust: "+chainErr, "trusted", strings.Join(sortedIDs(eff), ","))
	}
	s.trust.mu.Lock()
	s.trust.chainErr, s.trust.broken, s.trust.full = chainErr, rp.stop != "", rp.full
	s.trust.stopAt, s.trust.recLost = rp.stopAt, !recOK
	if s.trust.timer != nil {
		s.trust.timer.Stop()
		s.trust.timer = nil
	}
	if !rp.nextDue.IsZero() { // an update whose notBefore is still ahead: apply it then
		s.trust.timer = time.AfterFunc(time.Until(rp.nextDue)+time.Second, func() {
			if s.ctx.Err() != nil {
				return
			}
			s.refreshTrust()
			s.pushTrustAll()
		})
	}
	s.trust.mu.Unlock()
	before := s.keys.Keys()
	s.keys.Set(eff)
	if s.rels != nil {
		s.rels.Flush() // cached releases are verified again against the new set
	}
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

// packageTrusted verifies a stored package's manifest against the trusted set now: the signer comes from the
// verified signature, not from the store's index.
func (s *Server) packageTrusted(p *packages.Package) bool {
	_, _, err := packages.Verify(s.keys, p.Manifest)
	return err == nil
}

// revokedPackages is, for templates, every stored package ("id@version") whose manifest does not verify now.
func (s *Server) revokedPackages() map[string]bool {
	out := map[string]bool{}
	if s.pkgs != nil {
		if ps, err := s.pkgs.List(); err == nil {
			for _, p := range ps {
				if !s.packageTrusted(p) {
					out[p.ID+"@"+p.Version] = true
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
