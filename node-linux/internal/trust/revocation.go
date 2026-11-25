// SPDX-License-Identifier: Apache-2.0

package trust

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Signed revocation lists (docs/REVOCATION.md): a small document, signed by a publisher key, that names the packages
// and recipes nobody may serve any more. The signature is the one manifests and recipes carry ({"signature":
// {"keyId", "sig"}} over the canonical JSON of the rest), checked with Keyring.Verify. The hub's reader is
// server/internal/revocation; testdata/revocations-vector.json is shared with it and the app.

// Revocation list format constants.
const (
	RevType        = "revocations"
	RevMaxBytes    = 64 << 10
	RevMaxEntries  = 256
	RevMaxValidity = 31 * 24 * time.Hour
	RevAny         = "*"
)

// Errors a revocation list is refused with.
var (
	ErrRevInvalid   = errors.New("invalid revocation list")
	ErrRevStale     = errors.New("revocation list is older than the one this node has (replay or rollback)")
	ErrRevExpired   = errors.New("revocation list has expired (notAfter)")
	ErrRevNotYet    = errors.New("revocation list is issued in the future (issuedAt)")
	ErrRevUntrusted = errors.New("revocation list is not signed by a trusted publisher key")
	ErrRevBadSig    = errors.New("revocation list signature does not verify")
)

// RevPackage is one revoked package: id, a version or "*", and optionally one manifest's SHA-256.
type RevPackage struct {
	ID             string `json:"id"`
	Version        string `json:"version"`
	ManifestSHA256 string `json:"manifestSha256,omitempty"`
}

// RevRecipe is one revoked recipe: id and a version (0 = every version).
type RevRecipe struct {
	ID      string `json:"id"`
	Version int64  `json:"version"`
}

// RevList is a parsed revocation list.
type RevList struct {
	Serial             int64
	IssuedAt, NotAfter time.Time
	Packages           []RevPackage
	Recipes            []RevRecipe
	Note               string
	Doc                map[string]any
}

var (
	revIDRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	revVerRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,63}$`)
	revShaRe  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	revKidRe  = regexp.MustCompile(`^[0-9a-f]{16}$`)
	revTop    = map[string]bool{"type": true, "schema": true, "serial": true, "issuedAt": true, "notAfter": true, "packages": true, "recipes": true, "note": true, "signature": true}
	revPkgKey = map[string]bool{"id": true, "version": true, "manifestSha256": true}
	revRecKey = map[string]bool{"id": true, "version": true}
)

func revBad(f string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrRevInvalid, fmt.Sprintf(f, a...))
}

func numOf(v any) (int64, bool) { return intField(map[string]any{"v": v}, "v") }

// ParseRevocations reads a list strictly (no unknown fields, no duplicate keys, at most RevMaxBytes). It checks
// neither the signature nor the times: see Check.
func ParseRevocations(b []byte) (*RevList, error) {
	if len(b) > RevMaxBytes {
		return nil, revBad("larger than %d bytes", RevMaxBytes)
	}
	doc, err := ParseObject(b)
	if err != nil {
		return nil, revBad("%v", err)
	}
	for k := range doc {
		if !revTop[k] {
			return nil, revBad("unknown field %q", k)
		}
	}
	if doc["type"] != RevType {
		return nil, revBad(`type must be "revocations"`)
	}
	if v, ok := numOf(doc["schema"]); !ok || v != 1 {
		return nil, revBad("schema must be 1")
	}
	l := &RevList{Doc: doc}
	var ok bool
	if l.Serial, ok = numOf(doc["serial"]); !ok || l.Serial < 1 {
		return nil, revBad("serial must be an integer ≥ 1")
	}
	if l.IssuedAt, err = timeField(doc, "issuedAt"); err != nil {
		return nil, revBad("%v", err)
	}
	if l.NotAfter, err = timeField(doc, "notAfter"); err != nil {
		return nil, revBad("%v", err)
	}
	if !l.IssuedAt.Before(l.NotAfter) || l.NotAfter.Sub(l.IssuedAt) > RevMaxValidity {
		return nil, revBad("issuedAt must be before notAfter, at most 31 days")
	}
	if raw, has := doc["packages"]; has {
		list, ok := raw.([]any)
		if !ok || len(list) > RevMaxEntries {
			return nil, revBad("packages must be a list of at most %d entries", RevMaxEntries)
		}
		for i, e := range list {
			m, ok := e.(map[string]any)
			if !ok {
				return nil, revBad("packages[%d]: want an object", i)
			}
			for k := range m {
				if !revPkgKey[k] {
					return nil, revBad("packages[%d]: unknown field %q", i, k)
				}
			}
			p := RevPackage{}
			p.ID, _ = m["id"].(string)
			p.Version, _ = m["version"].(string)
			if !revIDRe.MatchString(p.ID) || (p.Version != RevAny && !revVerRe.MatchString(p.Version)) {
				return nil, revBad("packages[%d]: bad id or version", i)
			}
			if raw, has := m["manifestSha256"]; has {
				if p.ManifestSHA256, _ = raw.(string); !revShaRe.MatchString(p.ManifestSHA256) {
					return nil, revBad("packages[%d]: manifestSha256 must be 64 lowercase hex", i)
				}
			}
			l.Packages = append(l.Packages, p)
		}
	}
	if raw, has := doc["recipes"]; has {
		list, ok := raw.([]any)
		if !ok || len(list) > RevMaxEntries {
			return nil, revBad("recipes must be a list of at most %d entries", RevMaxEntries)
		}
		for i, e := range list {
			m, ok := e.(map[string]any)
			if !ok {
				return nil, revBad("recipes[%d]: want an object", i)
			}
			for k := range m {
				if !revRecKey[k] {
					return nil, revBad("recipes[%d]: unknown field %q", i, k)
				}
			}
			r := RevRecipe{}
			r.ID, _ = m["id"].(string)
			if !revIDRe.MatchString(r.ID) {
				return nil, revBad("recipes[%d]: bad id", i)
			}
			if m["version"] != RevAny {
				v, ok := numOf(m["version"])
				if !ok || v < 1 {
					return nil, revBad(`recipes[%d]: version must be an integer ≥ 1 or "*"`, i)
				}
				r.Version = v
			}
			l.Recipes = append(l.Recipes, r)
		}
	}
	if raw, has := doc["note"]; has {
		s, ok := raw.(string)
		if !ok || len([]rune(s)) > 500 {
			return nil, revBad("note must be a string of at most 500 characters")
		}
		l.Note = s
	}
	if raw, has := doc["signature"]; has {
		m, ok := raw.(map[string]any)
		kid, _ := m["keyId"].(string)
		sig, _ := m["sig"].(string)
		if !ok || len(m) != 2 || !revKidRe.MatchString(kid) || sig == "" {
			return nil, revBad(`signature: want {"keyId": <16 lowercase hex>, "sig": <base64>}`)
		}
	}
	return l, nil
}

// Verify checks the signature against keys and returns the signing keyId.
func (l *RevList) Verify(keys *Keyring) (string, error) {
	kid, err := keys.Verify(l.Doc)
	switch {
	case err == nil:
		return kid, nil
	case errors.Is(err, ErrUnsigned), errors.Is(err, ErrUnknownKey):
		return kid, fmt.Errorf("%w: %v", ErrRevUntrusted, err)
	}
	return kid, fmt.Errorf("%w: %w", ErrRevBadSig, err)
}

// Check verifies the signature and that the list may be taken at now (issued no later than now + ClockSkew, not
// expired).
func (l *RevList) Check(keys *Keyring, now time.Time) (string, error) {
	kid, err := l.Verify(keys)
	if err != nil {
		return kid, err
	}
	if now.Add(ClockSkew).Before(l.IssuedAt) {
		return kid, fmt.Errorf("%w: %s", ErrRevNotYet, l.IssuedAt.Format(TimeLayout))
	}
	if !now.Before(l.NotAfter) {
		return kid, fmt.Errorf("%w: %s", ErrRevExpired, l.NotAfter.Format(TimeLayout))
	}
	return kid, nil
}

// Expired reports whether the list is missing or past its notAfter.
func (l *RevList) Expired(now time.Time) bool { return l == nil || !now.Before(l.NotAfter) }

// PackageRevoked reports whether the list names this package. A model without a manifest hash ("") matches every
// entry for its id and version (an entry for one manifest then fails closed).
func (l *RevList) PackageRevoked(id, version, manifestSHA256 string) bool {
	if l == nil {
		return false
	}
	for _, p := range l.Packages {
		if p.ID != id || (p.Version != RevAny && p.Version != version) {
			continue
		}
		if p.ManifestSHA256 == "" || manifestSHA256 == "" || strings.EqualFold(p.ManifestSHA256, manifestSHA256) {
			return true
		}
	}
	return false
}

// RecipeRevoked reports whether the list names this recipe version.
func (l *RevList) RecipeRevoked(id string, version int64) bool {
	if l == nil {
		return false
	}
	for _, r := range l.Recipes {
		if r.ID == id && (r.Version == 0 || r.Version == version) {
			return true
		}
	}
	return false
}
