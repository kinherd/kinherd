// SPDX-License-Identifier: Apache-2.0

package pkg

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The version in a quarantined manifest is not verified (its key is no longer trusted): it never shapes a path.
func TestQuarantineTraversalVersion(t *testing.T) {
	root := filepath.Join(t.TempDir(), "models")
	dir := filepath.Join(root, "evil")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	mf := `{"id":"evil","version":"../../../x","signature":{"keyId":"65b60673d6ed884b","sig":"AA=="}}`
	if err := os.WriteFile(filepath.Join(dir, ManifestName), []byte(mf), 0o600); err != nil {
		t.Fatal(err)
	}
	moved, errs := QuarantineRevoked(root, map[string]bool{"65b60673d6ed884b": true}, "test", time.Unix(1700000000, 0))
	if len(errs) != 0 || len(moved) != 1 {
		t.Fatalf("moved %v, errs %v", moved, errs)
	}
	if filepath.Dir(moved[0].Dir) != QuarantineDir(root) || moved[0].Version != "unknown" || !strings.HasPrefix(filepath.Base(moved[0].Dir), "evil@unknown-") {
		t.Fatalf("quarantined at %s (version %q)", moved[0].Dir, moved[0].Version)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(root), "x-1700000000")); !os.IsNotExist(err) {
		t.Fatalf("escaped the quarantine: %v", err)
	}
	// a directory outside root is refused
	if _, err := Quarantine(root, filepath.Join(t.TempDir(), "evil"), "1", "k", "test", time.Now()); err == nil {
		t.Error("quarantined a directory outside the models root")
	}
	// and such a version never passes the manifest check
	doc := tinyManifest([]byte("m"), []byte("l"))
	doc["version"] = "../x"
	if _, err := ParseManifest(doc); err == nil || !strings.Contains(err.Error(), "version") {
		t.Errorf("ParseManifest accepted a path as version: %v", err)
	}
}
