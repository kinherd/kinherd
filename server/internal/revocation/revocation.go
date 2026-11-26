// SPDX-License-Identifier: Apache-2.0

// Package revocation reads, signs and checks signed revocation lists (docs/REVOCATION.md): a small document, signed
// by a publisher key, that names the packages and recipes nobody may serve any more. The signature is the one
// manifests and recipes carry ({"signature": {"keyId", "sig"}} over the canonical JSON of the rest), so the same
// verifier checks it on the hub, the Linux node and the app.
package revocation

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/signing"
	"kinherd.dev/hub/server/internal/trustupdate"
)

const (
	Type        = "revocations"
	Schema      = 1
	MaxBytes    = 64 << 10
	MaxEntries  = 256                 // packages, and recipes, each
	MaxValidity = 31 * 24 * time.Hour // notAfter − issuedAt
	ClockSkew   = 5 * time.Minute     // issuedAt may be this far ahead of the reader's clock
	MaxSerial   = 1 << 53
	// MaxStep is the largest serial jump from the current list: a list with a huge serial cannot lock every later
	// one out. A reader without a list takes any serial.
	MaxStep     = 1000
	MaxNoteLen  = 500
	TimeLayout  = trustupdate.TimeLayout
	DefaultDays = 7
	// DefaultMaxAge is how long a node may go without hearing from its hub before the list counts as stale.
	DefaultMaxAge = 24 * time.Hour
	// Any matches every version.
	Any = "*"
)

var (
	ErrInvalid   = errors.New("invalid revocation list")
	ErrStale     = errors.New("revocation list is not newer than the current one (replay or rollback)")
	ErrExpired   = errors.New("revocation list has expired (notAfter)")
	ErrNotYet    = errors.New("revocation list is issued in the future (issuedAt)")
	ErrUntrusted = errors.New("revocation list is not signed by a trusted publisher key")
	ErrBadSig    = errors.New("revocation list signature does not verify")
)

// Package is one revoked package: id, a version or "*", and optionally the SHA-256 of one signed manifest.
type Package struct {
	ID             string `json:"id"`
	Version        string `json:"version"`
	ManifestSHA256 string `json:"manifestSha256,omitempty"`
}

// Recipe is one revoked recipe: id and a version (0 = "*").
type Recipe struct {
	ID      string
	Version int64
}

// MarshalJSON writes the version as a number, or "*".
func (r Recipe) MarshalJSON() ([]byte, error) {
	var v any = r.Version
	if r.Version == 0 {
		v = Any
	}
	return json.Marshal(map[string]any{"id": r.ID, "version": v})
}

// List is a parsed revocation list.
type List struct {
	Serial             int64
	IssuedAt, NotAfter time.Time
	Packages           []Package
	Recipes            []Recipe
	Note               string
	KeyID              string         // the keyId its signature names ("" when unsigned)
	Doc                map[string]any // the document as received
}

var (
	idRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	verRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,63}$`)
	shaRe    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	keyIDRe  = regexp.MustCompile(`^[0-9a-f]{16}$`)
	timeRe   = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z$`)
	topKeys  = map[string]bool{"type": true, "schema": true, "serial": true, "issuedAt": true, "notAfter": true, "packages": true, "recipes": true, "note": true, signing.SignatureField: true}
	pkgKeys  = map[string]bool{"id": true, "version": true, "manifestSha256": true}
	recpKeys = map[string]bool{"id": true, "version": true}
)

func bad(f string, a ...any) error { return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(f, a...)) }

// Parse reads a list strictly (no unknown fields, no duplicate keys, at most MaxBytes). It does not check the
// signature or the times: see Check.
func Parse(b []byte) (*List, error) {
	if len(b) > MaxBytes {
		return nil, bad("larger than %d bytes", MaxBytes)
	}
	doc, err := trustupdate.ParseObject(b)
	if err != nil {
		return nil, bad("%v", err)
	}
	return FromDoc(doc)
}

// FromDoc checks a decoded document.
func FromDoc(doc map[string]any) (*List, error) {
	for k := range doc {
		if !topKeys[k] {
			return nil, bad("unknown field %q", k)
		}
	}
	if doc["type"] != Type {
		return nil, bad(`type must be "revocations"`)
	}
	if v, ok := intField(doc["schema"]); !ok || v != Schema {
		return nil, bad("schema must be 1")
	}
	l := &List{Doc: doc}
	var ok bool
	if l.Serial, ok = intField(doc["serial"]); !ok || l.Serial < 1 {
		return nil, bad("serial must be an integer ≥ 1")
	}
	var err error
	if l.IssuedAt, err = timeField(doc, "issuedAt"); err != nil {
		return nil, err
	}
	if l.NotAfter, err = timeField(doc, "notAfter"); err != nil {
		return nil, err
	}
	if !l.IssuedAt.Before(l.NotAfter) {
		return nil, bad("issuedAt must be before notAfter")
	}
	if l.NotAfter.Sub(l.IssuedAt) > MaxValidity {
		return nil, bad("notAfter may be at most %d days after issuedAt", int(MaxValidity/(24*time.Hour)))
	}
	if raw, has := doc["packages"]; has {
		list, ok := raw.([]any)
		if !ok || len(list) > MaxEntries {
			return nil, bad("packages must be a list of at most %d entries", MaxEntries)
		}
		for i, e := range list {
			m, ok := e.(map[string]any)
			if !ok {
				return nil, bad("packages[%d]: want {id, version, manifestSha256?}", i)
			}
			for k := range m {
				if !pkgKeys[k] {
					return nil, bad("packages[%d]: unknown field %q", i, k)
				}
			}
			p := Package{}
			p.ID, _ = m["id"].(string)
			p.Version, _ = m["version"].(string)
			if !idRe.MatchString(p.ID) {
				return nil, bad("packages[%d]: id must match %s", i, idRe)
			}
			if p.Version != Any && !verRe.MatchString(p.Version) {
				return nil, bad(`packages[%d]: version must be a package version or "*"`, i)
			}
			if raw, has := m["manifestSha256"]; has {
				s, _ := raw.(string)
				if !shaRe.MatchString(s) {
					return nil, bad("packages[%d]: manifestSha256 must be 64 lowercase hex", i)
				}
				p.ManifestSHA256 = s
			}
			l.Packages = append(l.Packages, p)
		}
	}
	if raw, has := doc["recipes"]; has {
		list, ok := raw.([]any)
		if !ok || len(list) > MaxEntries {
			return nil, bad("recipes must be a list of at most %d entries", MaxEntries)
		}
		for i, e := range list {
			m, ok := e.(map[string]any)
			if !ok {
				return nil, bad("recipes[%d]: want {id, version}", i)
			}
			for k := range m {
				if !recpKeys[k] {
					return nil, bad("recipes[%d]: unknown field %q", i, k)
				}
			}
			r := Recipe{}
			r.ID, _ = m["id"].(string)
			if !idRe.MatchString(r.ID) {
				return nil, bad("recipes[%d]: id must match %s", i, idRe)
			}
			if m["version"] != Any {
				v, ok := intField(m["version"])
				if !ok || v < 1 {
					return nil, bad(`recipes[%d]: version must be an integer ≥ 1 or "*"`, i)
				}
				r.Version = v
			}
			l.Recipes = append(l.Recipes, r)
		}
	}
	if raw, has := doc["note"]; has {
		s, ok := raw.(string)
		if !ok || len([]rune(s)) > MaxNoteLen {
			return nil, bad("note must be a string of at most %d characters", MaxNoteLen)
		}
		l.Note = s
	}
	if raw, has := doc[signing.SignatureField]; has {
		m, ok := raw.(map[string]any)
		kid, _ := m["keyId"].(string)
		sig, _ := m["sig"].(string)
		if !ok || len(m) != 2 || !keyIDRe.MatchString(kid) || sig == "" {
			return nil, bad(`signature: want {"keyId": <16 lowercase hex>, "sig": <base64>}`)
		}
		l.KeyID = kid
	}
	return l, nil
}

func intField(v any) (int64, bool) {
	var f float64
	switch x := v.(type) {
	case json.Number:
		p, err := strconv.ParseFloat(string(x), 64)
		if err != nil {
			return 0, false
		}
		f = p
	case float64:
		f = x
	case int:
		f = float64(x)
	case int64:
		f = float64(x)
	default:
		return 0, false
	}
	if f != math.Trunc(f) || math.Abs(f) > MaxSerial {
		return 0, false
	}
	return int64(f), true
}

func timeField(doc map[string]any, k string) (time.Time, error) {
	s, _ := doc[k].(string)
	if !timeRe.MatchString(s) {
		return time.Time{}, bad("%s must be a UTC time like 2026-11-26T12:00:00Z", k)
	}
	t, err := time.Parse(TimeLayout, s)
	if err != nil {
		return time.Time{}, bad("%s: %v", k, err)
	}
	return t, nil
}

// Verify checks the signature against keys and returns the signing keyId.
func (l *List) Verify(keys *signing.Keyring) (string, error) {
	kid, err := keys.Verify(l.Doc)
	if err != nil {
		if errors.Is(err, signing.ErrUnsigned) || errors.Is(err, signing.ErrUnknownKey) {
			return kid, fmt.Errorf("%w: %v", ErrUntrusted, err)
		}
		return kid, fmt.Errorf("%w: %w", ErrBadSig, err)
	}
	return kid, nil
}

// Check verifies the signature and that the list may be taken now: issued no later than now + ClockSkew and not
// expired. It does not compare serials.
func (l *List) Check(keys *signing.Keyring, now time.Time) (string, error) {
	kid, err := l.Verify(keys)
	if err != nil {
		return kid, err
	}
	if now.Add(ClockSkew).Before(l.IssuedAt) {
		return kid, fmt.Errorf("%w: %s", ErrNotYet, l.IssuedAt.Format(TimeLayout))
	}
	if !now.Before(l.NotAfter) {
		return kid, fmt.Errorf("%w: %s", ErrExpired, l.NotAfter.Format(TimeLayout))
	}
	return kid, nil
}

// Expired reports whether the list is past its notAfter at now.
func (l *List) Expired(now time.Time) bool { return l == nil || !now.Before(l.NotAfter) }

// PackageRevoked reports whether the list names this package. manifestSHA256 "" (a model with no signed manifest,
// or one that did not report it) matches every entry for its id and version: an entry for one manifest then
// fails closed.
func (l *List) PackageRevoked(id, version, manifestSHA256 string) bool {
	if l == nil {
		return false
	}
	for _, p := range l.Packages {
		if p.ID != id || (p.Version != Any && p.Version != version) {
			continue
		}
		if p.ManifestSHA256 == "" || manifestSHA256 == "" || strings.EqualFold(p.ManifestSHA256, manifestSHA256) {
			return true
		}
	}
	return false
}

// RecipeRevoked reports whether the list names this recipe version.
func (l *List) RecipeRevoked(id string, version int64) bool {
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

// Canonical is the canonical JSON of the whole document (with its signature), as the hub stores and sends it.
func (l *List) Canonical() []byte {
	b, _ := signing.Canonical(l.Doc)
	return b
}

// New builds an unsigned list.
func New(serial int64, issuedAt, notAfter time.Time, pkgs []Package, recipes []Recipe, note string) map[string]any {
	doc := map[string]any{"type": Type, "schema": Schema, "serial": serial,
		"issuedAt": issuedAt.UTC().Format(TimeLayout), "notAfter": notAfter.UTC().Format(TimeLayout)}
	if len(pkgs) > 0 {
		a := make([]any, len(pkgs))
		for i, p := range pkgs {
			e := map[string]any{"id": p.ID, "version": p.Version}
			if p.ManifestSHA256 != "" {
				e["manifestSha256"] = p.ManifestSHA256
			}
			a[i] = e
		}
		doc["packages"] = a
	}
	if len(recipes) > 0 {
		a := make([]any, len(recipes))
		for i, r := range recipes {
			var v any = r.Version
			if r.Version == 0 {
				v = Any
			}
			a[i] = map[string]any{"id": r.ID, "version": v}
		}
		doc["recipes"] = a
	}
	if note != "" {
		doc["note"] = note
	}
	return doc
}

// Sign checks doc and sets its signature for priv (replacing any other).
func Sign(doc map[string]any, priv ed25519.PrivateKey) (signing.Signature, error) {
	delete(doc, signing.SignatureField)
	if _, err := FromDoc(doc); err != nil {
		return signing.Signature{}, err
	}
	return signing.Sign(doc, priv)
}

// ParsePackageArg reads "id@version" or "id@version#sha256" ("id" alone means every version).
func ParsePackageArg(s string) (Package, error) {
	s, sha, _ := strings.Cut(s, "#")
	id, ver, found := strings.Cut(s, "@")
	if !found {
		ver = Any
	}
	p := Package{ID: id, Version: ver, ManifestSHA256: strings.ToLower(sha)}
	if !idRe.MatchString(p.ID) || (p.Version != Any && !verRe.MatchString(p.Version)) || (p.ManifestSHA256 != "" && !shaRe.MatchString(p.ManifestSHA256)) {
		return p, fmt.Errorf("%q: want ID[@VERSION|@*][#MANIFEST_SHA256]", s)
	}
	return p, nil
}

// ParseRecipeArg reads "id@version" or "id" / "id@*" (every version).
func ParseRecipeArg(s string) (Recipe, error) {
	id, ver, found := strings.Cut(s, "@")
	r := Recipe{ID: id}
	if found && ver != Any {
		v, err := strconv.ParseInt(ver, 10, 64)
		if err != nil || v < 1 {
			return r, fmt.Errorf("%q: want ID[@VERSION|@*]", s)
		}
		r.Version = v
	}
	if !idRe.MatchString(r.ID) {
		return r, fmt.Errorf("%q: want ID[@VERSION|@*]", s)
	}
	return r, nil
}
