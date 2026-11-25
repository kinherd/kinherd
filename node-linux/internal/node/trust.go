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

// LoadTrust is the node's publisher trust: trust.json when it belongs to this pairing, else the pinned keys.
func LoadTrust(p config.Paths, creds *config.Credentials, log *slog.Logger) trust.State {
	pinned := trust.State{Keys: creds.Publishers}
	b, err := os.ReadFile(TrustPath(p))
	if errors.Is(err, os.ErrNotExist) {
		return pinned
	}
	var f TrustFile
	if err == nil {
		err = json.Unmarshal(b, &f)
	}
	if err == nil {
		_, err = trust.NewKeyring(f.Keys)
	}
	switch {
	case err != nil:
		log.Warn("trust.json unreadable; using the publisher keys pinned at pairing", "err", err)
		return pinned
	case f.PairedAt != creds.PairedAt || len(f.Keys) == 0:
		return pinned // from an earlier pairing
	}
	return f.State
}

// ApplyTrust applies trust updates (raw JSON documents, any order) to the node's trust and saves the result. It
// logs each update it applies or refuses and returns the new state and whether it changed.
func ApplyTrust(p config.Paths, creds *config.Credentials, raws []json.RawMessage, now time.Time, log *slog.Logger) (trust.State, bool, error) {
	trustMu.Lock()
	defer trustMu.Unlock()
	st := LoadTrust(p, creds, log)
	var us []*trust.Update
	for i, raw := range raws {
		u, err := trust.ParseUpdate(raw)
		if err != nil {
			log.Warn("trust update refused", "index", i, "reason", err)
			continue
		}
		us = append(us, u)
	}
	next, outs := trust.ApplyChain(st, us, now)
	for _, o := range outs {
		if o.Err != nil {
			log.Warn("trust update refused", "serial", o.Serial, "reason", o.Err)
			continue
		}
		log.Info("publisher trust updated", "serial", o.Serial, "signers", strings.Join(o.Change.Signers, ","),
			"added", strings.Join(o.Change.Added, ","), "removed", strings.Join(o.Change.Removed, ","), "trusted", strings.Join(keyIDs(next.Keys), ","))
	}
	if next.Serial == st.Serial {
		return st, false, nil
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
	st, changed, err := ApplyTrust(n.Paths, n.Creds, f.Updates, time.Now(), n.Log)
	if err != nil {
		n.Log.Error("trust update not applied", "err", err)
		return
	}
	if changed {
		n.trustChanged(st.Keys)
	}
}

// trustChanged makes keys the trusted set and enforces it. A removed key's packages stop serving at once
// (servable); unloading and quarantine wait for a recipe install that is running (enforceMu).
func (n *Node) trustChanged(keys []trust.Key) {
	if err := n.Keys.Replace(keys); err != nil {
		n.Log.Error("trust update not applied", "err", err)
		return
	}
	n.mu.Lock()
	n.trustStamp = trustStamp(n.Paths)
	n.mu.Unlock()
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
func (n *Node) reloadTrust() {
	stamp := trustStamp(n.Paths)
	n.mu.Lock()
	same := stamp == n.trustStamp
	n.trustStamp = stamp
	n.mu.Unlock()
	if same {
		return
	}
	keys := LoadTrust(n.Paths, n.Creds, n.Log).Keys
	want := keyIDs(keys)
	sort.Strings(want)
	if strings.Join(want, ",") == strings.Join(n.Keys.IDs(), ",") {
		return
	}
	n.Log.Info("trust.json changed on disk; publisher keys reloaded", "trusted", strings.Join(want, ","))
	n.trustChanged(keys)
}

// trustedKeys is what New starts the keyring with.
func trustedKeys(p config.Paths, creds *config.Credentials, log *slog.Logger) []trust.Key {
	if log == nil {
		log = slog.Default()
	}
	return LoadTrust(p, creds, log).Keys
}
