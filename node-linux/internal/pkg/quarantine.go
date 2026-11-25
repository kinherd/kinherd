// SPDX-License-Identifier: Apache-2.0

package pkg

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"kinherd.dev/hub/node-linux/internal/trust"
)

// Quarantine (docs/MODEL_PACKAGE.md, *When a publisher key is removed*): a package signed by a publisher key the
// node no longer trusts is moved to <models>/.quarantine/<id>@<version>-<unix time>. Scan skips dot directories, so
// a quarantined package is never loaded again; nothing deletes it automatically. Installing the package again
// (signed by a trusted key) puts a fresh copy in <models>/<id>.

// QuarantineDirName is the quarantine directory under the models root.
const QuarantineDirName = ".quarantine"

const quarantineInfo = "quarantine.json"

// Quarantined is one package in quarantine.
type Quarantined struct {
	ID      string    `json:"id"`
	Version string    `json:"version"`
	KeyID   string    `json:"keyId"`
	Reason  string    `json:"reason"`
	At      time.Time `json:"at"`
	Dir     string    `json:"dir"`
}

// QuarantineDir is <root>/.quarantine.
func QuarantineDir(root string) string { return filepath.Join(root, QuarantineDirName) }

// ClaimedKeyID is the keyId the manifest in dir says signed it (lowercase), without verifying anything; "" when
// the manifest is missing, unreadable or unsigned.
func ClaimedKeyID(dir string) (id, version string) {
	b, err := readLimited(filepath.Join(dir, ManifestName), MaxManifest)
	if err != nil {
		return "", ""
	}
	doc, err := trust.ParseObject(b) // strict, exact field names: what Load and Verify read
	if err != nil {
		return "", ""
	}
	version, _ = doc["version"].(string)
	if sig, ok := doc["signature"].(map[string]any); ok {
		id, _ = sig["keyId"].(string)
	}
	return strings.ToLower(strings.TrimSpace(id)), version
}

// Quarantine moves the package directory dir (<root>/<id>) into the quarantine and records why.
func Quarantine(root, dir, version, keyID, reason string, now time.Time) (Quarantined, error) {
	id := filepath.Base(dir)
	// version comes from a manifest that is not verified (its key is no longer trusted): never let it shape a path
	if !VersionRe.MatchString(version) {
		version = "unknown"
	}
	q := Quarantined{ID: id, Version: version, KeyID: keyID, Reason: reason, At: now.UTC().Truncate(time.Second)}
	if !idRe.MatchString(id) || filepath.Clean(filepath.Dir(dir)) != filepath.Clean(root) {
		return q, fmt.Errorf("quarantine %s: not a package directory of %s", dir, root)
	}
	qdir := QuarantineDir(root)
	if err := os.MkdirAll(qdir, 0o700); err != nil {
		return q, err
	}
	base := id + "@" + version + "-" + strconv.FormatInt(now.Unix(), 10)
	dst := filepath.Join(qdir, base)
	for i := 2; ; i++ {
		if _, err := os.Lstat(dst); errors.Is(err, os.ErrNotExist) {
			break
		}
		dst = filepath.Join(qdir, base+"-"+strconv.Itoa(i))
	}
	if rel, err := filepath.Rel(qdir, dst); err != nil || rel != filepath.Base(dst) || strings.HasPrefix(rel, ".") {
		return q, fmt.Errorf("quarantine %s: %q is not inside %s", id, dst, qdir)
	}
	if err := os.Rename(dir, dst); err != nil {
		return q, fmt.Errorf("quarantine %s: %w", id, err)
	}
	q.Dir = dst
	b, _ := json.MarshalIndent(q, "", "  ")
	_ = os.WriteFile(filepath.Join(dst, quarantineInfo), append(b, '\n'), 0o600)
	return q, nil
}

// QuarantineRevoked moves every package directory under root whose manifest claims a key in revoked into the
// quarantine; it returns what it moved and the directories it could not move (name → error).
func QuarantineRevoked(root string, revoked map[string]bool, reason string, now time.Time) ([]Quarantined, map[string]string) {
	if len(revoked) == 0 {
		return nil, nil
	}
	var out []Quarantined
	errs := map[string]string{}
	ents, _ := os.ReadDir(root)
	for _, e := range ents {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		dir := filepath.Join(root, e.Name())
		kid, version := ClaimedKeyID(dir)
		if kid == "" || !revoked[kid] {
			continue
		}
		q, err := Quarantine(root, dir, version, kid, reason, now)
		if err != nil {
			errs[e.Name()] = err.Error()
			continue
		}
		out = append(out, q)
	}
	return out, errs
}

// ManifestSum is the SHA-256 (hex) of the manifest.json in dir, "" when it cannot be read.
func ManifestSum(dir string) string {
	b, err := readLimited(filepath.Join(dir, ManifestName), MaxManifest)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// QuarantineMatching moves every package directory under root that match names (by its directory name = id, the
// version and the manifest's SHA-256, none of them verified) into the quarantine with reason (a signed revocation
// list, docs/REVOCATION.md). It returns what it moved and the directories it could not move (name → error).
func QuarantineMatching(root string, match func(id, version, manifestSHA256 string) bool, reason string, now time.Time) ([]Quarantined, map[string]string) {
	var out []Quarantined
	errs := map[string]string{}
	ents, _ := os.ReadDir(root)
	for _, e := range ents {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		dir := filepath.Join(root, e.Name())
		kid, version := ClaimedKeyID(dir)
		if !match(e.Name(), version, ManifestSum(dir)) {
			continue
		}
		q, err := Quarantine(root, dir, version, kid, reason, now)
		if err != nil {
			errs[e.Name()] = err.Error()
			continue
		}
		out = append(out, q)
	}
	return out, errs
}

// ListQuarantine lists the quarantine, oldest first.
func ListQuarantine(root string) []Quarantined {
	qdir := QuarantineDir(root)
	ents, _ := os.ReadDir(qdir)
	var out []Quarantined
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(qdir, e.Name())
		var q Quarantined
		if b, err := os.ReadFile(filepath.Join(dir, quarantineInfo)); err == nil {
			_ = json.Unmarshal(b, &q)
		}
		if q.ID == "" { // no record: what the name and manifest say
			q.ID, _, _ = strings.Cut(e.Name(), "@")
			q.KeyID, q.Version = ClaimedKeyID(dir)
		}
		q.Dir = dir
		out = append(out, q)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out
}

// Revocations is <state>/publisher-keys.json: the publisher keys the node trusted when it last looked, and the
// keys it trusted once and no longer does (keyId → when that was first seen). A package signed by a revoked key is
// quarantined; a key that becomes trusted again leaves the revoked list.
type Revocations struct {
	Trusted []string          `json:"trusted"`
	Revoked map[string]string `json:"revoked,omitempty"`
}

// ErrCorruptRecord: the record did not parse; it was kept aside as <path>.bad and a new one started.
var ErrCorruptRecord = errors.New("publisher-keys.json is corrupt; kept aside as publisher-keys.json.bad")

// UpdateRevocations compares the keyring with the last recorded trust, saves the result with save and returns
// the keys newly or still revoked. It only decides which packages are moved to quarantine: whether a package
// loads depends on the keyring alone. The first call (no record) revokes nothing.
func UpdateRevocations(path string, keys *trust.Keyring, now time.Time, save func(string, any) error) (map[string]bool, error) {
	var r Revocations
	known := false
	var corrupt error
	if b, err := os.ReadFile(path); err == nil {
		if json.Unmarshal(b, &r) == nil {
			known = true
		} else {
			r = Revocations{}
			corrupt = ErrCorruptRecord
			if err := os.Rename(path, path+".bad"); err != nil {
				corrupt = fmt.Errorf("%w (%v)", ErrCorruptRecord, err)
			}
		}
	}
	cur := map[string]bool{}
	for _, id := range keys.IDs() {
		cur[id] = true
	}
	if r.Revoked == nil {
		r.Revoked = map[string]string{}
	}
	if known {
		for _, id := range r.Trusted {
			if !cur[id] && r.Revoked[id] == "" {
				r.Revoked[id] = now.UTC().Format(time.RFC3339)
			}
		}
	}
	for id := range cur {
		delete(r.Revoked, id)
	}
	r.Trusted = keys.IDs()
	if r.Trusted == nil {
		r.Trusted = []string{}
	}
	out := map[string]bool{}
	for id := range r.Revoked {
		out[id] = true
	}
	if err := save(path, r); err != nil {
		return out, err
	}
	return out, corrupt
}
