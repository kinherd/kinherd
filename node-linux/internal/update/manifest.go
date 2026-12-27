// SPDX-License-Identifier: Apache-2.0

// Package update keeps the Linux node up to date from its own hub (docs/UPDATES.md): it reads the hub's signed
// update manifest (GET /updates/manifest.json, Ed25519 by a publisher key the node trusts, the same trust and
// trust-update chain as recipes and packages), downloads the new binary (and TFLite library) from the hub, LAN
// listener first, checks sha256 and size against the signed manifest, proves the new binary in a trial run (it
// must connect to the hub and load what the running node loaded) and only then swaps it in, keeping the previous
// version for a rollback.
package update

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"kinherd.dev/hub/node-linux/internal/trust"
)

const maxManifest = 256 << 10

var (
	ErrInvalid = errors.New("invalid update manifest")
	shaRe      = regexp.MustCompile(`^[0-9a-f]{64}$`)
	nameRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	relRe      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,63}$`)
	// versionRe is the hub's (server/internal/releases): a manifest version the hub would refuse is refused here.
	versionRe = regexp.MustCompile(`^(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})(-[0-9A-Za-z.-]{1,32})?$`)
)

// Artifact is one file of a release.
type Artifact struct {
	Name       string `json:"name"`
	Platform   string `json:"platform"`
	Kind       string `json:"kind"`
	URL        string `json:"url"`
	SHA256     string `json:"sha256"`
	Size       int64  `json:"size"`
	MinVersion string `json:"minVersion"`
}

// Manifest is a verified update manifest.
type Manifest struct {
	Type        string     `json:"type"`
	Schema      int        `json:"schema"`
	Channel     string     `json:"channel"`
	Release     string     `json:"release"`
	Version     string     `json:"version"`
	PublishedAt string     `json:"publishedAt"`
	Artifacts   []Artifact `json:"artifacts"`
	Notes       string     `json:"notes"`
	KeyID       string     `json:"-"`
}

// Find is the artifact of a kind for a platform.
func (m *Manifest) Find(kind, platform string) (Artifact, bool) {
	for _, a := range m.Artifacts {
		if a.Kind == kind && a.Platform == platform {
			return a, true
		}
	}
	return Artifact{}, false
}

// Verify checks the signature against keys and the fields the node relies on.
func Verify(b []byte, keys *trust.Keyring) (*Manifest, error) {
	if len(b) > maxManifest {
		return nil, fmt.Errorf("%w: larger than %d KB", ErrInvalid, maxManifest>>10)
	}
	doc, kid, err := keys.VerifyJSON(b)
	if err != nil {
		return nil, fmt.Errorf("%w: signature: %v", ErrInvalid, err)
	}
	_ = doc
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	m.KeyID = kid
	switch {
	case m.Type != "update" || m.Schema != 1:
		return nil, fmt.Errorf("%w: not an update manifest (type update, schema 1)", ErrInvalid)
	case !relRe.MatchString(m.Release):
		return nil, fmt.Errorf("%w: release name", ErrInvalid)
	case !validVersion(m.Version):
		return nil, fmt.Errorf("%w: version %q", ErrInvalid, m.Version)
	}
	for _, a := range m.Artifacts {
		if !nameRe.MatchString(a.Name) || !shaRe.MatchString(a.SHA256) || a.Size < 0 || a.URL != "/downloads/"+m.Release+"/"+a.Name ||
			(a.MinVersion != "" && !validVersion(a.MinVersion)) {
			return nil, fmt.Errorf("%w: artifact %q", ErrInvalid, a.Name)
		}
	}
	return &m, nil
}

// validVersion is the hub's rule for a manifest version: MAJOR.MINOR.PATCH without leading zeros or a "v", and an
// optional non-empty pre-release. Compare stays lenient, since it also orders the node's own version.
func validVersion(v string) bool { return versionRe.MatchString(v) }

type ver struct {
	n   [3]int
	pre string
}

func parse(s string) (ver, bool) {
	var v ver
	core, pre, dash := strings.Cut(strings.TrimPrefix(s, "v"), "-")
	if dash && pre == "" {
		return v, false // "1.2.3-" is not "1.2.3"
	}
	v.pre = pre
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return v, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || !allDigits(p) { // Atoi also takes "+2" and "-0"
			return v, false
		}
		v.n[i] = n
	}
	return v, true
}

// Compare orders MAJOR.MINOR.PATCH[-pre] versions like the hub (server/internal/releases); unparseable sorts first.
func Compare(a, b string) int {
	pa, oka := parse(a)
	pb, okb := parse(b)
	switch {
	case !oka && !okb:
		return strings.Compare(a, b)
	case !oka:
		return -1
	case !okb:
		return 1
	}
	for i := 0; i < 3; i++ {
		if pa.n[i] != pb.n[i] {
			if pa.n[i] < pb.n[i] {
				return -1
			}
			return 1
		}
	}
	switch {
	case pa.pre == pb.pre:
		return 0
	case pa.pre == "":
		return 1
	case pb.pre == "":
		return -1
	}
	return comparePre(pa.pre, pb.pre)
}

// comparePre orders two pre-release strings by SemVer 2.0 rule 11: dot-separated identifiers left to right; numeric
// ones (digits only) compare as numbers, leading zeros ignored, and sort before alphanumeric ones, which compare in
// ASCII order; when one runs out first it sorts first. Same code as the hub's (server/internal/releases), checked by
// TestComparePreIsTheHubs.
func comparePre(a, b string) int {
	for {
		x, ra, mx := strings.Cut(a, ".")
		y, rb, my := strings.Cut(b, ".")
		xn, yn := allDigits(x), allDigits(y)
		switch {
		case xn && yn:
			x, y = strings.TrimLeft(x, "0"), strings.TrimLeft(y, "0") // as digit strings: no overflow
			if len(x) != len(y) {
				return cmpInt(len(x), len(y))
			}
			if c := strings.Compare(x, y); c != 0 {
				return c
			}
		case xn:
			return -1
		case yn:
			return 1
		default:
			if c := strings.Compare(x, y); c != 0 {
				return c
			}
		}
		switch {
		case !mx && !my:
			return 0
		case !mx:
			return -1
		case !my:
			return 1
		}
		a, b = ra, rb
	}
}

func cmpInt(a, b int) int {
	if a < b {
		return -1
	}
	return 1
}

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s != ""
}
