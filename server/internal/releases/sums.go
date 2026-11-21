// SPDX-License-Identifier: Apache-2.0

package releases

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"kinherd.dev/hub/server/internal/signing"
)

// SHA256SUMS (written by node-release.yml) and its detached signature SHA256SUMS.sig (written on the publisher's
// machine by `kinherd release sign-sums`, format in server/internal/signing/sums.go). The signed manifest already
// covers every file; the signed SHA256SUMS is for verifiers that cannot check canonical JSON: install.sh with
// openssl, and people checking a download by hand.
const (
	SumsName    = "SHA256SUMS"
	SumsSigName = "SHA256SUMS.sig"
	maxSums     = 64 << 10
)

var sumsLineRe = regexp.MustCompile(`^([0-9a-f]{64}) [ *]([A-Za-z0-9][A-Za-z0-9._-]{0,127})$`)

// ParseSums reads sha256sum output ("<hex>  <name>" or "<hex> *<name>"): name → sha256.
func ParseSums(b []byte) (map[string]string, error) {
	if len(b) > maxSums {
		return nil, fmt.Errorf("%w: %s is larger than %d KB", ErrInvalid, SumsName, maxSums>>10)
	}
	if len(b) == 0 || b[len(b)-1] != '\n' {
		return nil, fmt.Errorf("%w: %s must be sha256sum lines ending in a newline", ErrInvalid, SumsName)
	}
	out := map[string]string{}
	for _, l := range strings.Split(string(b[:len(b)-1]), "\n") {
		m := sumsLineRe.FindStringSubmatch(l)
		if m == nil {
			return nil, fmt.Errorf("%w: %s: line %q is not \"<sha256>  <name>\"", ErrInvalid, SumsName, l)
		}
		if _, dup := out[m[2]]; dup {
			return nil, fmt.Errorf("%w: %s lists %s twice", ErrInvalid, SumsName, m[2])
		}
		out[m[2]] = m[1]
	}
	return out, nil
}

// CheckSums checks that SHA256SUMS lists every file of the manifest (except itself and its signature) with the
// manifest's sha256, and nothing else.
func CheckSums(m *Manifest, sums []byte) error {
	got, err := ParseSums(sums)
	if err != nil {
		return err
	}
	for _, a := range m.Artifacts {
		if a.Name == SumsName || a.Name == SumsSigName {
			continue
		}
		switch sum, ok := got[a.Name]; {
		case !ok:
			return fmt.Errorf("%w: %s does not list %s", ErrInvalid, SumsName, a.Name)
		case sum != a.SHA256:
			return fmt.Errorf("%w: %s says %s has sha256 %s, the manifest says %s", ErrInvalid, SumsName, a.Name, sum, a.SHA256)
		}
		delete(got, a.Name)
	}
	if len(got) > 0 {
		var extra []string
		for n := range got {
			extra = append(extra, n)
		}
		sort.Strings(extra)
		return fmt.Errorf("%w: %s lists files the manifest does not: %s", ErrInvalid, SumsName, strings.Join(extra, ", "))
	}
	return nil
}

// VerifySums checks a release's SHA256SUMS.sig against keys, and SHA256SUMS against the manifest. It returns the
// trusted keyIds that signed.
func VerifySums(keys *signing.Keyring, m *Manifest, sums, sig []byte) ([]string, error) {
	if err := CheckSums(m, sums); err != nil {
		return nil, err
	}
	kids, err := keys.VerifySums(m.Release, sums, sig)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return kids, nil
}

// SignSumsDir signs dir/SHA256SUMS for the release dir/release.json names and writes dir/SHA256SUMS.sig (with
// keepOthers, other keys' signatures already there are kept: dual signing). SHA256SUMS must match the files in dir
// and the manifest. It then lists SHA256SUMS.sig in release.json (dropping release.json's signature when that
// changes it), so release.json must be signed after this. It reports whether release.json changed.
func SignSumsDir(dir string, sign func(release string, sums []byte) (signing.Signature, error), keepOthers bool) (bool, error) {
	manPath := filepath.Join(dir, ManifestName)
	raw, err := os.ReadFile(manPath)
	if err != nil {
		return false, err
	}
	m, _, err := Parse(raw)
	if err != nil {
		return false, err
	}
	sums, err := os.ReadFile(filepath.Join(dir, SumsName))
	if err != nil {
		return false, err
	}
	if err := CheckSums(m, sums); err != nil {
		return false, err
	}
	for _, a := range m.Artifacts {
		if a.Name == SumsSigName {
			continue
		}
		if sum, n, err := hashFile(filepath.Join(dir, a.Name)); err != nil {
			return false, fmt.Errorf("%s: %w", a.Name, err)
		} else if sum != a.SHA256 || n != a.Size {
			return false, fmt.Errorf("%s has sha256 %s (%d bytes), the manifest says %s (%d bytes)", a.Name, sum, n, a.SHA256, a.Size)
		}
	}
	sig, err := sign(m.Release, sums)
	if err != nil {
		return false, err
	}
	sf := &signing.SumsSignature{Release: m.Release}
	if keepOthers {
		if old, err := os.ReadFile(filepath.Join(dir, SumsSigName)); err == nil {
			if o, err := signing.ParseSumsSig(old); err == nil && o.Release == m.Release {
				sf = o
			}
		}
	}
	sf.Add(sig)
	out := sf.Marshal()
	if err := os.WriteFile(filepath.Join(dir, SumsSigName), out, 0o644); err != nil {
		return false, err
	}
	sum, n, err := hashFile(filepath.Join(dir, SumsSigName))
	if err != nil {
		return false, err
	}
	entry := Artifact{Name: SumsSigName, Kind: "signature", URL: URL(m.Release, SumsSigName), SHA256: sum, Size: n}
	if a, ok := m.Artifact(SumsSigName); ok && a == entry {
		return false, nil
	}
	var arts []Artifact
	for _, a := range m.Artifacts {
		if a.Name != SumsSigName {
			arts = append(arts, a)
		}
	}
	m.Artifacts = append(arts, entry)
	sort.Slice(m.Artifacts, func(i, j int) bool { return m.Artifacts[i].Name < m.Artifacts[j].Name })
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(m); err != nil {
		return false, err
	}
	if _, _, err := Parse(buf.Bytes()); err != nil {
		return false, err
	}
	return true, os.WriteFile(manPath, buf.Bytes(), 0o644)
}
