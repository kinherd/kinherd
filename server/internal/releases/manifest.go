// SPDX-License-Identifier: Apache-2.0

// Package releases is the hub's release store and the signed update manifest (docs/UPDATES.md).
//
// A release is a directory of files (node binaries for Linux and macOS, the TFLite C library per architecture, Android
// APKs, install.sh, SHA256SUMS, the kinherd CLI) plus release.json: the update manifest, canonical JSON signed with
// Ed25519 by a publisher key the hub trusts (the same trust as recipes and model packages). Every file of the
// release is listed in the manifest with its sha256 and size, so the hub stores, and nodes install, only what a
// publisher signed.
package releases

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/signing"
)

const (
	Type         = "update"
	Schema       = 1
	ManifestName = "release.json"
	MaxManifest  = 256 << 10
	MaxFiles     = 64
	MaxNotes     = 4000
	TimeLayout   = "2006-01-02T15:04:05Z"
)

var ErrInvalid = errors.New("invalid release")

var (
	ReleaseRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,63}$`)
	FileRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	channelRe  = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	versionRe  = regexp.MustCompile(`^(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})(-[0-9A-Za-z.-]{1,32})?$`)
	shaRe      = regexp.MustCompile(`^[0-9a-f]{64}$`)
	platformRe = regexp.MustCompile(`^(linux|darwin|android)-[a-z0-9]{1,16}$`)
	timeRe     = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z$`)
)

// Kinds of artifact. node, tflite and apk are what nodes update themselves with.
var Kinds = map[string]bool{"node": true, "tflite": true, "apk": true, "installer": true, "cli": true, "checksums": true, "signature": true}

var topKeys = map[string]bool{"type": true, "schema": true, "channel": true, "release": true, "version": true, "publishedAt": true,
	"artifacts": true, "notes": true, signing.SignatureField: true}

var artifactKeys = map[string]bool{"name": true, "platform": true, "kind": true, "url": true, "sha256": true, "size": true,
	"minVersion": true, "versionCode": true, "buildType": true}

// Artifact is one file of a release.
type Artifact struct {
	Name        string `json:"name"`
	Platform    string `json:"platform,omitempty"` // linux-amd64, linux-arm64, android-litert2, android-nnapi, darwin-arm64, …
	Kind        string `json:"kind"`
	URL         string `json:"url"` // relative to the hub: /downloads/<release>/<name>
	SHA256      string `json:"sha256"`
	Size        int64  `json:"size"`
	MinVersion  string `json:"minVersion,omitempty"`  // a node older than this must reinstall instead of updating
	VersionCode int64  `json:"versionCode,omitempty"` // apk: the Android versionCode
	BuildType   string `json:"buildType,omitempty"`   // apk: release | debug
}

// Manifest is a parsed update manifest.
type Manifest struct {
	Type        string     `json:"type"`
	Schema      int        `json:"schema"`
	Channel     string     `json:"channel"`
	Release     string     `json:"release"`
	Version     string     `json:"version"`
	PublishedAt string     `json:"publishedAt"`
	Artifacts   []Artifact `json:"artifacts"`
	Notes       string     `json:"notes,omitempty"`
}

// URL is where the hub serves a file of a release.
func URL(release, name string) string { return "/downloads/" + release + "/" + name }

// Artifact finds a file by name.
func (m *Manifest) Artifact(name string) (Artifact, bool) {
	for _, a := range m.Artifacts {
		if a.Name == name {
			return a, true
		}
	}
	return Artifact{}, false
}

func bad(f string, a ...any) error { return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(f, a...)) }

// Parse validates an update manifest (signed or not) without checking its signature.
func Parse(b []byte) (*Manifest, map[string]any, error) {
	if len(b) > MaxManifest {
		return nil, nil, bad("%s is larger than %d KB", ManifestName, MaxManifest>>10)
	}
	v, err := signing.Decode(b)
	if err != nil {
		return nil, nil, bad("%s: %v", ManifestName, err)
	}
	doc, ok := v.(map[string]any)
	if !ok {
		return nil, nil, bad("%s must be a JSON object", ManifestName)
	}
	for k := range doc {
		if !topKeys[k] {
			return nil, nil, bad("unknown field %q", k)
		}
	}
	for _, list := range [][]any{asList(doc["artifacts"])} {
		for i, e := range list {
			m, _ := e.(map[string]any)
			for k := range m {
				if !artifactKeys[k] {
					return nil, nil, bad("artifacts[%d]: unknown field %q", i, k)
				}
			}
		}
	}
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, nil, bad("%s: %v", ManifestName, err)
	}
	var errs []string
	if m.Type != Type {
		errs = append(errs, `type must be "update"`)
	}
	if m.Schema != Schema {
		errs = append(errs, "schema must be 1")
	}
	if !channelRe.MatchString(m.Channel) {
		errs = append(errs, "channel: [a-z][a-z0-9-]{0,31}")
	}
	if !ReleaseRe.MatchString(m.Release) {
		errs = append(errs, "release: [A-Za-z0-9][A-Za-z0-9._+-]{0,63} (a directory name)")
	}
	if !versionRe.MatchString(m.Version) {
		errs = append(errs, "version: MAJOR.MINOR.PATCH[-pre]")
	}
	if !timeRe.MatchString(m.PublishedAt) {
		errs = append(errs, "publishedAt: YYYY-MM-DDTHH:MM:SSZ")
	} else if _, err := time.Parse(TimeLayout, m.PublishedAt); err != nil {
		errs = append(errs, "publishedAt: not a valid time")
	}
	if len([]rune(m.Notes)) > MaxNotes {
		errs = append(errs, fmt.Sprintf("notes: at most %d characters", MaxNotes))
	}
	if len(m.Artifacts) == 0 || len(m.Artifacts) > MaxFiles {
		errs = append(errs, fmt.Sprintf("artifacts: 1 to %d files", MaxFiles))
	}
	seen := map[string]bool{}
	for i, a := range m.Artifacts {
		where := fmt.Sprintf("artifacts[%d]", i)
		switch {
		case !FileRe.MatchString(a.Name) || a.Name == ManifestName:
			errs = append(errs, where+".name: a plain file name other than "+ManifestName)
			continue
		case seen[a.Name]:
			errs = append(errs, where+": "+a.Name+" listed twice")
			continue
		}
		seen[a.Name] = true
		if !Kinds[a.Kind] {
			errs = append(errs, where+".kind: node, tflite, apk, installer, cli, checksums or signature")
		}
		if (a.Kind == "signature") != (a.Name == SumsSigName) {
			errs = append(errs, where+": kind signature is "+SumsSigName+" (the detached signature of "+SumsName+"), and only that")
		}
		if a.Platform != "" && !platformRe.MatchString(a.Platform) {
			errs = append(errs, where+".platform: e.g. linux-amd64, android-litert2")
		}
		if (a.Kind == "node" || a.Kind == "tflite" || a.Kind == "apk" || a.Kind == "cli") && a.Platform == "" {
			errs = append(errs, where+".platform: required for kind "+a.Kind)
		}
		if a.URL != URL(m.Release, a.Name) {
			errs = append(errs, where+".url: must be "+URL(m.Release, a.Name))
		}
		if !shaRe.MatchString(a.SHA256) {
			errs = append(errs, where+".sha256: 64 lowercase hex characters")
		}
		if a.Size < 0 {
			errs = append(errs, where+".size: ≥ 0")
		}
		if a.MinVersion != "" && !versionRe.MatchString(a.MinVersion) {
			errs = append(errs, where+".minVersion: MAJOR.MINOR.PATCH")
		}
		if a.Kind != "apk" && (a.VersionCode != 0 || a.BuildType != "") {
			errs = append(errs, where+": versionCode and buildType are for kind apk")
		}
		if a.BuildType != "" && a.BuildType != "release" && a.BuildType != "debug" {
			errs = append(errs, where+".buildType: release or debug")
		}
		if a.VersionCode < 0 {
			errs = append(errs, where+".versionCode: ≥ 0")
		}
	}
	if len(errs) > 0 {
		return nil, nil, bad("%s: %s", ManifestName, strings.Join(errs, "; "))
	}
	return &m, doc, nil
}

func asList(v any) []any { l, _ := v.([]any); return l }

// Verify parses and checks the signature against keys.
func Verify(keys *signing.Keyring, b []byte) (*Manifest, string, error) {
	m, doc, err := Parse(b)
	if err != nil {
		return nil, "", err
	}
	kid, err := keys.Verify(doc)
	if err != nil {
		return m, kid, fmt.Errorf("%w: %s signature: %v", ErrInvalid, ManifestName, err)
	}
	return m, kid, nil
}

// CompareVersions orders MAJOR.MINOR.PATCH[-pre] versions (a pre-release sorts before its release; pre-releases
// by comparePre, so rc.10 sorts after rc.9). Unparseable versions sort first.
func CompareVersions(a, b string) int {
	pa, oka := splitVersion(a)
	pb, okb := splitVersion(b)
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
// ASCII order; when one runs out first it sorts first. The node (node-linux/internal/update) keeps an identical copy.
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

type ver struct {
	n   [3]int
	pre string
}

// splitVersion is the node's parse (node-linux/internal/update), checked by its TestCompareIsTheHubs.
func splitVersion(s string) (ver, bool) {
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

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s != ""
}
