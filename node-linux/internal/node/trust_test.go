// SPDX-License-Identifier: Apache-2.0

package node

import (
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/trust"
)

// The shared vector (throwaway keys): pinned A; update 1 (by A) adds B, update 2 (by B) removes A.
func trustVector(t *testing.T) (pinned []trust.Key, updates []json.RawMessage) {
	t.Helper()
	b, err := os.ReadFile("../trust/testdata/trust-update-vector.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Trusted []trust.Key       `json:"trusted"`
		Updates []json.RawMessage `json:"updates"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v.Trusted, v.Updates
}

func TestTrustFrameRotatesKeys(t *testing.T) {
	pinned, ups := trustVector(t)
	dir := t.TempDir()
	p := config.Paths{Config: filepath.Join(dir, "c"), Data: filepath.Join(dir, "d"), State: filepath.Join(dir, "s")}
	creds := &config.Credentials{Publishers: pinned, PairedAt: "2026-11-01T00:00:00Z"}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	n, err := New(p, config.Defaults(), creds, log, "test")
	if err != nil {
		t.Fatal(err)
	}
	newID := "5540ee3de4e09522"

	// update 2 alone is refused (its signer is not trusted yet); nothing is written
	frame, _ := json.Marshal(map[string]any{"type": "trust", "updates": ups[1:]})
	n.Frame("trust", frame, nil)
	if _, err := os.Stat(TrustPath(p)); !os.IsNotExist(err) || n.Keys.IDs()[0] != pinned[0].KeyID {
		t.Fatalf("refused update changed trust: %v %v", err, n.Keys.IDs())
	}

	frame, _ = json.Marshal(map[string]any{"type": "trust", "updates": ups})
	n.Frame("trust", frame, nil)
	if ids := n.Keys.IDs(); len(ids) != 1 || ids[0] != newID {
		t.Fatalf("keyring after the chain: %v", ids)
	}
	st := LoadTrust(p, creds, log)
	if st.Serial != 2 || len(st.Keys) != 1 || st.Keys[0].KeyID != newID {
		t.Fatalf("trust.json: %+v", st)
	}
	if fi, _ := os.Stat(TrustPath(p)); fi.Mode().Perm() != 0o600 {
		t.Fatalf("trust.json mode %v", fi.Mode())
	}
	// a restart starts with the rotated keys; the chain again is a no-op
	n2, _ := New(p, config.Defaults(), creds, log, "test")
	if ids := n2.Keys.IDs(); len(ids) != 1 || ids[0] != newID {
		t.Fatalf("after restart: %v", ids)
	}
	if _, changed, err := ApplyTrust(p, creds, ups, time.Now(), log); err != nil || changed {
		t.Fatalf("replay: %v %v", changed, err)
	}
	// a new pairing ignores the old trust.json
	re := &config.Credentials{Publishers: pinned, PairedAt: "2026-12-01T00:00:00Z"}
	if st := LoadTrust(p, re, log); st.Serial != 0 || st.Keys[0].KeyID != pinned[0].KeyID {
		t.Fatalf("after re-pairing: %+v", st)
	}
}
