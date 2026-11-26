// SPDX-License-Identifier: Apache-2.0

package server

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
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
	mu         sync.RWMutex
	chainErr   string            // what is wrong with the chain or the record (fail closed)
	broken     bool              // the replay stopped: no update can follow
	stopAt     int64             // the serial where it stopped (0: it did not)
	stopDamage bool              // the stop row is damaged: repair may delete it
	stop       string            // why it stopped
	rec        recordState       // how the record of configured keys stands
	full       trustupdate.State // every stored update applied: what the next upload must follow
	timer      *time.Timer       // refresh when a stored update's notBefore arrives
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
	eff        map[string]ed25519.PublicKey // trusted now (before the record subtracts)
	full       trustupdate.State            // every update applied, also those not due yet
	stop       string                       // why the replay stopped, "" when it did not
	stopAt     int64                        // the serial where it stopped
	stopDamage bool                         // the stop row is damaged (does not parse, or no key the replay held signed it)
	ignored    []int64                      // updates whose removals could not be verified either
	nextDue    time.Time                    // the earliest notBefore still ahead
	applied    int64                        // the highest serial applied now
	early      []int64                      // updates whose removals applied past a pending one
}

// MaxAhead bounds how far ahead of now an uploaded update's notBefore may be.
const MaxAhead = 7 * 24 * time.Hour

// stripped is st without the keys in drop (configured once, not configured now): they never sign or count.
func stripped(st trustupdate.State, drop map[string]bool) trustupdate.State {
	if len(drop) == 0 {
		return st
	}
	var keys []trustupdate.Key
	for _, k := range st.Keys {
		if !drop[k.KeyID] {
			keys = append(keys, k)
		}
	}
	st.Keys = keys
	return st
}

// validRemover: u is signed by enough keys of st (its removals may apply even where its adds may not).
func validRemover(u *trustupdate.Update, st trustupdate.State) bool {
	signers, err := u.Signers(trustupdate.KeyMap(st.Keys))
	return err == nil && len(signers) >= max(st.Threshold, 1)
}

// replayChain replays rows from cfgKeys. drop are keys configured once and not now: they are taken out of the
// state before every step. Rows at or below appliedBefore were applied already: never pending again (a clock
// moved back).
func replayChain(cfgKeys map[string]ed25519.PublicKey, drop map[string]bool, rows []trustRow, now time.Time, appliedBefore int64, early map[int64]bool) replay {
	sort.Slice(rows, func(i, j int) bool { return rows[i].serial < rows[j].serial })
	st := trustupdate.State{Keys: toKeys(cfgKeys)}
	rp := replay{full: st}
	// raw is the chain as stored, without taking dropped keys out: it only decides whose removals count, so a key
	// dropped from the configuration can never bring back a key it had removed (removals only take trust away).
	raw := st
	effState, pending := st, false
	removedLater := map[string]bool{}
	for _, r := range rows {
		u, err := trustupdate.Parse([]byte(r.doc))
		if err != nil {
			if rp.stop == "" {
				rp.stop, rp.stopAt, rp.stopDamage = fmt.Sprintf("stored trust update %d does not parse (%v)", r.serial, err), r.serial, true
			} else {
				rp.ignored = append(rp.ignored, r.serial)
			}
			continue
		}
		rawBefore, rawOK := raw, false
		if next, _, rerr := trustupdate.Apply(raw, u, u.NotBefore); rerr == nil {
			raw, rawOK = next, true
		} else if validRemover(u, raw) { // e.g. its adds would exceed limits: its removals still count
			rawOK = true
		}
		if rp.stop != "" { // after the stop: removals only, when validly signed against the stored chain at that point
			if rawOK {
				for _, id := range u.Remove {
					removedLater[id] = true
				}
			} else {
				rp.ignored = append(rp.ignored, r.serial)
			}
			continue
		}
		due := r.serial <= appliedBefore || !now.Add(trustupdate.ClockSkew).Before(u.NotBefore)
		if pending && (due || early[r.serial]) && validRemover(u, stripped(effState, drop)) {
			// past a pending update: removals now, when signed by enough keys of the due-only state (never a key
			// a pending update adds), so a future-dated update cannot delay a revocation; adds wait
			gone := map[string]bool{}
			for _, id := range u.Remove {
				removedLater[id], gone[id] = true, true
			}
			effState = stripped(effState, gone)
			rp.early = append(rp.early, r.serial)
		}
		next, _, aerr := trustupdate.Apply(stripped(rp.full, drop), u, u.NotBefore) // as of its own time: it was checked when stored
		if aerr != nil {
			// signed (verifiably, with its public key from the stored chain) by a key the configuration dropped: the
			// stop is the configuration's doing; a row that only claims such a keyId is damaged
			dropped := map[string]ed25519.PublicKey{}
			for id, pub := range trustupdate.KeyMap(rawBefore.Keys) {
				if drop[id] {
					dropped[id] = pub
				}
			}
			sigs, serr := u.Signers(dropped)
			byDropped := serr == nil && len(sigs) > 0
			for _, id := range u.SignerIDs() { // a dropped key whose public key is unknown here: fail closed on repair
				if drop[id] && dropped[id] == nil {
					byDropped = true
				}
			}
			rp.stop, rp.stopAt = fmt.Sprintf("stored trust update %d does not apply (%v)", r.serial, aerr), r.serial
			rp.stopDamage = !rawOK && !byDropped // no key the stored chain held signed it: a damaged row
			if rawOK {
				for _, id := range u.Remove {
					removedLater[id] = true
				}
			}
			continue
		}
		rp.full = stripped(next, drop)
		if !pending && due {
			effState, rp.applied = rp.full, r.serial
			continue
		}
		pending = true // not due yet: it and the adds of every later update wait (removals: see above)
		if !due && (rp.nextDue.IsZero() || u.NotBefore.Before(rp.nextDue)) {
			rp.nextDue = u.NotBefore
		}
	}
	rp.eff = trustupdate.KeyMap(effState.Keys)
	for id := range removedLater {
		delete(rp.eff, id)
	}
	return rp
}

// timerDelay is how long to wait before refreshing for an update due at due: at most a day (then the timer is
// armed again), never zero or negative.
func timerDelay(due, now time.Time) time.Duration {
	d := due.Sub(now) + time.Second
	if d <= 0 {
		slog.Warn("trust update due in the past still pending; checking again in a minute", "notBefore", due)
		d = time.Minute
	}
	return min(d, 24*time.Hour)
}

// recordState is how the record of configured keys stands.
type recordState int

const (
	recordOK      recordState = iota
	recordMissing             // no row while trust updates are stored
	recordBad                 // the row cannot be read or parsed
)

// configuredRecord reads the record of keys ever configured. A hub with no stored trust update starts it from the
// configuration; with stored updates and no record (an upgrade, or a lost row) only configured keys are trusted
// until an admin starts it once (POST /v1/admin/trust/repair {"resetConfiguredRecord": true}).
func (s *Server) configuredRecord(haveRows bool) (ever map[string]bool, state recordState, problem string) {
	ever = map[string]bool{}
	v, found, err := s.st.LookupMeta(metaConfigured)
	var rec struct {
		V          int      `json:"v"`
		Configured []string `json:"configured"`
	}
	switch {
	case err != nil:
		return nil, recordBad, "the record of configured publisher keys cannot be read (" + err.Error() + "): keys added by trust updates are not trusted"
	case !found && haveRows:
		return nil, recordMissing, "the record of configured publisher keys is missing while trust updates are stored (after an upgrade, call POST /v1/admin/trust/repair {\"resetConfiguredRecord\": true} once): keys added by trust updates are not trusted"
	case found:
		if err := json.Unmarshal([]byte(v), &rec); err != nil || rec.V != 1 {
			return nil, recordBad, "the record of configured publisher keys is unreadable: keys added by trust updates are not trusted"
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
			return nil, recordBad, "cannot write the record of configured publisher keys (" + err.Error() + "): keys added by trust updates are not trusted"
		}
	}
	return ever, recordOK, ""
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

const (
	metaApplied = "trust_applied_serial"
	metaEarly   = "trust_early_removals" // serials whose removals applied past a pending update
)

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
		s.refreshRevocations() // the stored lists still count (fail closed: none verifies against an empty set)
		return nil
	}
	var rows []trustRow
	for _, r := range stored {
		rows = append(rows, trustRow{serial: r.Serial, doc: r.Doc})
	}
	ever, recState, recProblem := s.configuredRecord(len(rows) > 0)
	drop := map[string]bool{} // configured once, not configured now: never sign or count
	for id := range ever {
		if s.cfgKeys[id] == nil {
			drop[id] = true
		}
	}
	metaProblem := ""
	appliedBefore, early, err := s.replayRecords(rows)
	if err != nil { // fail closed: configured keys only, no update can follow
		slog.Error("publisher trust: " + err.Error())
		metaProblem = err.Error()
	}
	rp := replayChain(s.cfgKeys, drop, rows, time.Now(), appliedBefore, early)
	if metaProblem == "" {
		if len(rp.early) > 0 {
			for _, n := range rp.early {
				early[n] = true
			}
			if err := s.saveEarly(rows, early); err != nil { // a clock moved back could undo them: fail closed
				metaProblem = "cannot record the early trust removals (" + err.Error() + "): keys added by trust updates are not trusted"
				slog.Error("publisher trust: " + metaProblem)
			}
		}
		if rp.applied > appliedBefore {
			if err := s.st.SetMeta(metaApplied, fmt.Sprint(rp.applied)); err != nil {
				slog.Warn("cannot record the applied trust serial", "err", err)
			}
		}
	}
	removedAny := allValidRemovals(s.cfgKeys, drop, rows)
	only := func(m map[string]ed25519.PublicKey) map[string]ed25519.PublicKey {
		if recState != recordOK || metaProblem != "" || rp.stop != "" {
			// a fallback only shrinks trust: configured keys (when a record is lost or unreadable) minus every key a
			// validly signed stored update removed, whatever its notBefore; nothing added
			for id := range m {
				if (recState != recordOK || metaProblem != "") && s.cfgKeys[id] == nil || removedAny[id] {
					delete(m, id)
				}
			}
		}
		return m
	}
	eff := only(rp.eff)
	rp.full.Keys = toKeys(only(trustupdate.KeyMap(rp.full.Keys)))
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
	if metaProblem != "" {
		problems = append(problems, metaProblem)
	}
	chainErr := strings.Join(problems, "; ")
	if chainErr != "" {
		slog.Error("publisher trust: "+chainErr, "trusted", strings.Join(sortedIDs(eff), ","))
	}
	s.trust.mu.Lock()
	s.trust.chainErr, s.trust.broken, s.trust.full = chainErr, rp.stop != "" || metaProblem != "", rp.full
	s.trust.stopAt, s.trust.stopDamage, s.trust.stop, s.trust.rec = rp.stopAt, rp.stopDamage, rp.stop, recState
	if s.trust.timer != nil {
		s.trust.timer.Stop()
		s.trust.timer = nil
	}
	if !rp.nextDue.IsZero() { // an update whose notBefore is still ahead: check again then (at most a day later)
		s.trust.timer = time.AfterFunc(timerDelay(rp.nextDue, time.Now()), func() {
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
	s.invalidateMarketCache() // shareable: a package of an untrusted key no longer counts as signed
	s.refreshRevocations()    // revocations.go: a list signed by a removed key no longer counts
	return s.recordTrust(before, eff)
}

// allValidRemovals are the keys removed by any stored update whose signatures meet the threshold against the
// stored chain's state at that point (dropped keys stripped), whatever its notBefore.
func allValidRemovals(cfgKeys map[string]ed25519.PublicKey, drop map[string]bool, rows []trustRow) map[string]bool {
	sort.Slice(rows, func(i, j int) bool { return rows[i].serial < rows[j].serial })
	st := trustupdate.State{Keys: toKeys(cfgKeys)}
	out := map[string]bool{}
	for _, r := range rows {
		u, err := trustupdate.Parse([]byte(r.doc))
		if err != nil {
			continue
		}
		if validRemover(u, stripped(st, drop)) {
			for _, id := range u.Remove {
				out[id] = true
			}
		}
		if next, _, err := trustupdate.Apply(st, u, u.NotBefore); err == nil {
			st = next
		}
	}
	return out
}

func rowHash(doc string) string { sum := sha256.Sum256([]byte(doc)); return hex.EncodeToString(sum[:]) }

type earlyEntry struct {
	Serial int64  `json:"serial"`
	SHA256 string `json:"sha256"` // of the stored row: an entry for a row that changed does not count
}

// replayRecords reads the applied serial and the early removals. A read error or a value that does not parse is an
// error (the caller fails closed); an entry whose row hash does not match the stored row is ignored.
func (s *Server) replayRecords(rows []trustRow) (int64, map[int64]bool, error) {
	var applied int64
	early := map[int64]bool{}
	v, found, err := s.st.LookupMeta(metaApplied)
	if err != nil {
		return 0, nil, fmt.Errorf("the applied trust serial cannot be read (%v): keys added by trust updates are not trusted", err)
	}
	if found {
		if _, err := fmt.Sscan(v, &applied); err != nil || applied < 0 {
			return 0, nil, fmt.Errorf("the applied trust serial %q is unreadable: keys added by trust updates are not trusted", v)
		}
	}
	v, found, err = s.st.LookupMeta(metaEarly)
	if err != nil {
		return 0, nil, fmt.Errorf("the record of early trust removals cannot be read (%v): keys added by trust updates are not trusted", err)
	}
	if found && v != "" {
		var list []earlyEntry
		if err := json.Unmarshal([]byte(v), &list); err != nil {
			var legacy []int64 // the first format: serials only; those up to the applied serial count
			if lerr := json.Unmarshal([]byte(v), &legacy); lerr != nil {
				return 0, nil, fmt.Errorf("the record of early trust removals is unreadable: keys added by trust updates are not trusted")
			}
			for _, n := range legacy {
				if n <= applied {
					early[n] = true
				}
			}
			return applied, early, nil
		}
		hash := map[int64]string{}
		for _, r := range rows {
			hash[r.serial] = rowHash(r.doc)
		}
		for _, e := range list {
			if hash[e.Serial] != "" && hash[e.Serial] == e.SHA256 {
				early[e.Serial] = true
			}
		}
	}
	return applied, early, nil
}

func (s *Server) saveEarly(rows []trustRow, early map[int64]bool) error {
	var list []earlyEntry
	for _, r := range rows {
		if early[r.serial] {
			list = append(list, earlyEntry{Serial: r.serial, SHA256: rowHash(r.doc)})
		}
	}
	b, _ := json.Marshal(list)
	return s.st.SetMeta(metaEarly, string(b))
}

// forgetFrom drops the applied serial and early removals at and after serial from (rows deleted by a repair).
func (s *Server) forgetFrom(from int64) error {
	if v, found, err := s.st.LookupMeta(metaApplied); err != nil {
		return err
	} else if found {
		var applied int64
		if _, err := fmt.Sscan(v, &applied); err != nil {
			return fmt.Errorf("the applied trust serial %q is unreadable; fix it first", v)
		}
		if applied >= from {
			if err := s.st.SetMeta(metaApplied, fmt.Sprint(from-1)); err != nil {
				return err
			}
		}
	}
	v, found, err := s.st.LookupMeta(metaEarly)
	if err != nil || !found {
		return err
	}
	var list, kept []earlyEntry
	if err := json.Unmarshal([]byte(v), &list); err != nil {
		var legacy []int64
		if lerr := json.Unmarshal([]byte(v), &legacy); lerr != nil {
			return fmt.Errorf("the record of early trust removals is unreadable; fix it first: %w", err)
		}
		for _, n := range legacy {
			list = append(list, earlyEntry{Serial: n}) // no hash: dropped by the next refresh if not re-earned
		}
	}
	for _, e := range list {
		if e.Serial < from {
			kept = append(kept, e)
		}
	}
	b, _ := json.Marshal(kept)
	return s.st.SetMeta(metaEarly, string(b))
}

// chainAddedIfReset lists the keys a reset of the record would trust (the chain adds them, they are not configured).
func (s *Server) chainAddedIfReset() []string {
	stored, err := s.st.TrustUpdates()
	if err != nil {
		return nil
	}
	var rows []trustRow
	for _, r := range stored {
		rows = append(rows, trustRow{serial: r.Serial, doc: r.Doc})
	}
	rp := replayChain(s.cfgKeys, nil, rows, time.Now(), 0, nil)
	var out []string
	for _, id := range sortedIDs(rp.eff) {
		if s.cfgKeys[id] == nil {
			out = append(out, id)
		}
	}
	return out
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
	return err == nil && !s.packageRevoked(p) // revocations.go: a revoked package is not served either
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
		if !s.keyRevoked(r.KeyID()) && !s.recipeRevoked(r.ID, r.Version) { // revocations.go
			out = append(out, r)
		}
	}
	return out
}
