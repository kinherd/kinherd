// SPDX-License-Identifier: Apache-2.0

package releases

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

var (
	nodeRe  = regexp.MustCompile(`^(?:kinherd|aigw)-node-(linux|darwin)-([a-z0-9]+)$`)
	tfRe    = regexp.MustCompile(`^libtensorflowlite_c-linux-([a-z0-9]+)\.so$`)
	apkRe   = regexp.MustCompile(`^app-([a-z0-9]+)-(release|debug)\.apk$`)
	cliRe   = regexp.MustCompile(`^(?:kinherd|aigw)-(linux|darwin)-([a-z0-9]+)$`)
	isNotes = func(n string) bool { return strings.HasSuffix(strings.ToLower(n), ".md") }
)

// Classify names a release file's kind and platform from the names node-release.yml gives them (kinherd-…; the
// aigw-… names of releases before the rename are still accepted).
func Classify(name string) (a Artifact, err error) {
	a.Name = name
	switch {
	case nodeRe.MatchString(name):
		m := nodeRe.FindStringSubmatch(name)
		a.Kind, a.Platform = "node", m[1]+"-"+m[2]
	case tfRe.MatchString(name):
		a.Kind, a.Platform = "tflite", "linux-"+tfRe.FindStringSubmatch(name)[1]
	case apkRe.MatchString(name):
		m := apkRe.FindStringSubmatch(name)
		a.Kind, a.Platform, a.BuildType = "apk", "android-"+m[1], m[2]
	case cliRe.MatchString(name):
		m := cliRe.FindStringSubmatch(name)
		a.Kind, a.Platform = "cli", m[1]+"-"+m[2]
	case name == "install.sh":
		a.Kind = "installer"
	case name == SumsName:
		a.Kind = "checksums"
	case name == SumsSigName:
		a.Kind = "signature"
	default:
		return a, fmt.Errorf("%s: not a release file name this tool knows (kinherd-node-OS-ARCH, libtensorflowlite_c-linux-ARCH.so, app-FLAVOR-TYPE.apk, kinherd-OS-ARCH, install.sh; aigw-… before the rename, SHA256SUMS, SHA256SUMS.sig)", name)
	}
	return a, nil
}

// GenerateOptions describe the release a directory holds.
type GenerateOptions struct {
	Channel, Release, Version, Notes string
	VersionCode                      int64  // the APKs' Android versionCode
	MinVersion                       string // optional, on the node artifacts
	PublishedAt                      time.Time
}

// Generate writes the unsigned manifest of the files in dir (every regular, non-hidden file except release.json
// and *.md notes), ready for `kinherd sign`.
func Generate(dir string, o GenerateOptions) ([]byte, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	if o.Channel == "" {
		o.Channel = "stable"
	}
	if o.PublishedAt.IsZero() {
		o.PublishedAt = time.Now()
	}
	m := Manifest{Type: Type, Schema: Schema, Channel: o.Channel, Release: o.Release, Version: o.Version,
		PublishedAt: o.PublishedAt.UTC().Format(TimeLayout), Notes: o.Notes}
	for _, e := range ents {
		n := e.Name()
		if !e.Type().IsRegular() || n == ManifestName || strings.HasPrefix(n, ".") || isNotes(n) {
			continue
		}
		a, err := Classify(n)
		if err != nil {
			return nil, err
		}
		if a.SHA256, a.Size, err = hashFile(filepath.Join(dir, n)); err != nil {
			return nil, err
		}
		a.URL = URL(o.Release, n)
		if a.Kind == "apk" {
			a.VersionCode = o.VersionCode
		}
		if a.Kind == "node" {
			a.MinVersion = o.MinVersion
		}
		m.Artifacts = append(m.Artifacts, a)
	}
	sort.Slice(m.Artifacts, func(i, j int) bool { return m.Artifacts[i].Name < m.Artifacts[j].Name })
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	b = append(b, '\n')
	if _, _, err := Parse(b); err != nil {
		return nil, err
	}
	return b, nil
}

func hashFile(p string) (string, int64, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// CheckDir verifies every file a manifest lists against dir (sha256 and size); missing files are errors.
func CheckDir(m *Manifest, dir string) error {
	for _, a := range m.Artifacts {
		sum, n, err := hashFile(filepath.Join(dir, a.Name))
		if err != nil {
			return fmt.Errorf("%s: %w", a.Name, err)
		}
		if sum != a.SHA256 || n != a.Size {
			return fmt.Errorf("%s has sha256 %s (%d bytes), the manifest says %s (%d bytes)", a.Name, sum, n, a.SHA256, a.Size)
		}
	}
	return nil
}
