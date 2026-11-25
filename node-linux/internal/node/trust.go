// SPDX-License-Identifier: Apache-2.0

package node

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/trust"
)

// Publisher trust after pairing (docs/RECIPES.md, *Rotating the publisher key with a trust update*): the keys
// pinned at pairing (credentials.json) are the root; signed trust updates from the hub ("trust" frame, pairing
// answer) move them on. The result lives in <config>/trust.json, written atomically, keys and serial together.

// TrustFile is trust.json.
type TrustFile struct {
	PairedAt string `json:"pairedAt"` // the pairing it belongs to: after a new pairing the pinned keys count again
	trust.State
	UpdatedAt string `json:"updatedAt"`
}

// TrustPath is trust.json's path.
func TrustPath(p config.Paths) string { return filepath.Join(p.Config, "trust.json") }

// trustMu serialises trust.json updates (one node per process).
var trustMu sync.Mutex

// trustPrevPath is the last good trust.json before the latest save; trustSerialPath records the highest serial
// applied for a pairing, so a lost trust.json never falls back to the keys pinned at pairing.
func trustPrevPath(p config.Paths) string   { return TrustPath(p) + ".prev" }
func trustSerialPath(p config.Paths) string { return filepath.Join(p.Config, "trust-serial.json") }

// RemoveTrust deletes trust.json and its companions (a new pairing starts over from the keys pinned then).
func RemoveTrust(p config.Paths) {
	for _, f := range []string{TrustPath(p), trustPrevPath(p), trustSerialPath(p)} {
		_ = os.Remove(f)
	}
}

type trustSerial struct {
	PairedAt string `json:"pairedAt"`
	Serial   int64  `json:"serial"`
}

func readTrustFile(path string) (TrustFile, error) {
	var f TrustFile
	b, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(b, &f)
	}
	if err == nil {
		_, err = trust.NewKeyring(f.Keys)
	}
	return f, err
}

// LoadTrust is the node's publisher trust: trust.json when it belongs to this pairing, else the pinned keys. When
// trust.json is lost or unreadable after an update was applied, it is the last good copy if that is as new, else
// nothing at all (see loadTrust).
func LoadTrust(p config.Paths, creds *config.Credentials, log *slog.Logger) trust.State {
	st, _ := loadTrust(p, creds, log)
	return st
}

// loadTrust also returns, when trust is locked, the serial a resent chain must reach (0: not locked). Locked means
// trust.json is lost or unreadable while a serial above 0 was applied for this pairing and no copy that new exists:
// the node then trusts no key (serves nothing signed) until the hub's chain, replayed from the pinned keys, reaches
// that serial again. It never falls back to the pinned keys then.
func loadTrust(p config.Paths, creds *config.Credentials, log *slog.Logger) (trust.State, int64) {
	pinned := trust.State{Keys: creds.Publishers}
	// the highest serial applied for this pairing; a record that exists but does not parse locks trust
	applied := int64(0)
	serialMissing := false
	if b, err := os.ReadFile(trustSerialPath(p)); err == nil {
		var rec trustSerial
		if json.Unmarshal(b, &rec) != nil {
			log.Error("trust-serial.json unreadable: no publisher key is trusted until the hub sends its trust chain again")
			applied = 1
		} else if rec.PairedAt == creds.PairedAt {
			applied = rec.Serial
		}
	} else if errors.Is(err, os.ErrNotExist) {
		serialMissing = true
	} else {
		log.Error("trust-serial.json unreadable: no publisher key is trusted until the hub sends its trust chain again", "err", err)
		applied = 1
	}
	usable := func(f TrustFile) bool { return f.PairedAt == creds.PairedAt && len(f.Keys) > 0 && f.Serial >= applied }
	f, err := readTrustFile(TrustPath(p))
	switch {
	case err == nil && usable(f):
		if serialMissing && f.Serial > 0 { // a node from before the record: start it, so a later loss locks
			if werr := config.WriteJSON(trustSerialPath(p), trustSerial{PairedAt: creds.PairedAt, Serial: f.Serial}); werr != nil {
				log.Warn("cannot record the applied trust serial", "err", werr)
			}
		}
		return f.State, 0
	case err == nil && applied == 0 && (f.PairedAt != creds.PairedAt || len(f.Keys) == 0):
		return pinned, 0 // from an earlier pairing, and nothing applied for this one
	case errors.Is(err, os.ErrNotExist) && applied == 0:
		return pinned, 0
	}
	why := "unreadable"
	if err == nil {
		why = fmt.Sprintf("not usable (serial %d, pairing %q, %d keys)", f.Serial, f.PairedAt, len(f.Keys))
	}
	if prev, perr := readTrustFile(trustPrevPath(p)); perr == nil && usable(prev) {
		log.Warn("trust.json "+why+"; using its last good copy", "err", err, "serial", prev.Serial)
		return prev.State, 0
	}
	if applied > 0 {
		log.Error("trust.json "+why+" after trust update serial "+fmt.Sprint(applied)+" was applied: no publisher key is trusted until the hub sends its trust chain again", "err", err)
		return trust.State{}, applied
	}
	log.Warn("trust.json unreadable; using the publisher keys pinned at pairing", "err", err)
	return pinned, 0
}

// ApplyTrust applies trust updates (raw JSON documents, any order) to the node's trust and saves the result. It
// logs each update it applies or refuses and returns the new state and whether it changed.
func ApplyTrust(p config.Paths, creds *config.Credentials, raws []json.RawMessage, now time.Time, log *slog.Logger) (trust.State, bool, error) {
	trustMu.Lock()
	defer trustMu.Unlock()
	return applyTrustLocked(p, creds, raws, now, log)
}

func applyTrustLocked(p config.Paths, creds *config.Credentials, raws []json.RawMessage, now time.Time, log *slog.Logger) (trust.State, bool, error) {
	st, locked := loadTrust(p, creds, log)
	base := st
	if locked > 0 { // replay from the root; accepted only when it gets back to where the node was
		base = trust.State{Keys: creds.Publishers}
	}
	var us []*trust.Update
	for i, raw := range raws {
		u, err := trust.ParseUpdate(raw)
		if err != nil {
			log.Warn("trust update refused", "index", i, "reason", err)
			continue
		}
		us = append(us, u)
	}
	next, outs := trust.ApplyChain(base, us, now)
	for _, o := range outs {
		if o.Err != nil {
			log.Warn("trust update refused", "serial", o.Serial, "reason", o.Err)
			continue
		}
		log.Info("publisher trust updated", "serial", o.Serial, "signers", strings.Join(o.Change.Signers, ","),
			"added", strings.Join(o.Change.Added, ","), "removed", strings.Join(o.Change.Removed, ","), "trusted", strings.Join(keyIDs(next.Keys), ","))
	}
	if locked > 0 && next.Serial < locked {
		if len(outs) > 0 {
			log.Warn("trust chain from the hub does not reach the serial this node had applied; still trusting no key", "reached", next.Serial, "need", locked)
		}
		return st, false, nil
	}
	if locked == 0 && next.Serial == st.Serial {
		return st, false, nil
	}
	if cur, err := readTrustFile(TrustPath(p)); err == nil && cur.PairedAt == creds.PairedAt {
		_ = config.WriteJSON(trustPrevPath(p), cur) // the last good copy
	}
	// the serial first: a crash before trust.json is written then locks trust instead of rolling it back
	if err := config.WriteJSON(trustSerialPath(p), trustSerial{PairedAt: creds.PairedAt, Serial: next.Serial}); err != nil {
		return st, false, fmt.Errorf("saving trust-serial.json: %w", err)
	}
	f := TrustFile{PairedAt: creds.PairedAt, State: next, UpdatedAt: now.UTC().Format(time.RFC3339)}
	if err := config.WriteJSON(TrustPath(p), f); err != nil {
		return st, false, fmt.Errorf("saving trust.json: %w", err)
	}
	return next, true, nil
}

func keyIDs(keys []trust.Key) []string {
	out := make([]string, len(keys))
	for i, k := range keys {
		out[i] = k.KeyID
	}
	return out
}

// onTrust handles the hub's {"type":"trust","updates":[…]} frame: the new keys are saved first, then trusted.
func (n *Node) onTrust(data []byte) {
	var f struct {
		Updates []json.RawMessage `json:"updates"`
	}
	if err := json.Unmarshal(data, &f); err != nil {
		n.Log.Warn("bad trust frame", "err", err)
		return
	}
	trustMu.Lock() // saved, then trusted: under one lock with reloadTrust
	st, changed, err := applyTrustLocked(n.Paths, n.Creds, f.Updates, time.Now(), n.Log)
	if err == nil && changed {
		err = n.setKeysLocked(st)
	}
	trustMu.Unlock()
	if err != nil {
		n.Log.Error("trust update not applied", "err", err)
		return
	}
	if changed {
		n.enforceChanged()
	}
}

// setKeysLocked makes st the keyring (trustMu held).
func (n *Node) setKeysLocked(st trust.State) error {
	if err := n.Keys.Replace(st.Keys); err != nil {
		return err
	}
	n.mu.Lock()
	n.trustSerial, n.trustStamp = st.Serial, trustStamp(n.Paths)
	n.mu.Unlock()
	return nil
}

// enforceChanged enforces a new keyring. A removed key's packages stop serving at once (servable); unloading and
// quarantine wait for a recipe install that is running (enforceMu).
func (n *Node) enforceChanged() {
	if n.link != nil {
		n.link.Nudge()
	}
	if n.enforceMu.TryLock() {
		defer n.enforceMu.Unlock()
		n.enforceTrustLocked()
		return
	}
	go n.enforceTrust()
}

// trustStamp identifies the content of trust.json (size and mtime), "" when it is missing.
func trustStamp(p config.Paths) string {
	fi, err := os.Stat(TrustPath(p))
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%d %d", fi.Size(), fi.ModTime().UnixNano())
}

// reloadTrust re-reads trust.json when it changed on disk (a local edit) and applies a different key set at once.
// It holds trustMu across read, compare and replace, and refuses a key set older (lower serial) than the keyring's.
func (n *Node) reloadTrust() {
	trustMu.Lock()
	stamp := trustStamp(n.Paths)
	n.mu.Lock()
	same, serial := stamp == n.trustStamp, n.trustSerial
	n.trustStamp = stamp
	n.mu.Unlock()
	if same {
		trustMu.Unlock()
		return
	}
	st := LoadTrust(n.Paths, n.Creds, n.Log)
	want := keyIDs(st.Keys)
	sort.Strings(want)
	switch {
	case st.Serial < serial:
		trustMu.Unlock()
		n.Log.Warn("trust.json changed on disk to an older trust update serial; ignored", "serial", st.Serial, "applied", serial)
		return
	case strings.Join(want, ",") == strings.Join(n.Keys.IDs(), ","):
		trustMu.Unlock()
		return
	}
	err := n.setKeysLocked(st)
	trustMu.Unlock()
	if err != nil {
		n.Log.Error("trust.json changed on disk but cannot be used", "err", err)
		return
	}
	n.Log.Info("trust.json changed on disk; publisher keys reloaded", "trusted", strings.Join(want, ","))
	n.enforceChanged()
}

// startTrust is what New starts the keyring with.
func startTrust(p config.Paths, creds *config.Credentials, log *slog.Logger) trust.State {
	if log == nil {
		log = slog.Default()
	}
	return LoadTrust(p, creds, log)
}
