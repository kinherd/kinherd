// SPDX-License-Identifier: Apache-2.0

package releases

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/signing"
)

// SignedFixture is a release directory as tools/release-to-hub.sh leaves it: a real SHA256SUMS, SHA256SUMS.sig by
// sumsKeys, and release.json signed by key.
func SignedFixture(t testing.TB, key ed25519.PrivateKey, sumsKeys []ed25519.PrivateKey, release, version string) (string, map[string][]byte) {
	t.Helper()
	dir := t.TempDir()
	files := map[string][]byte{
		"kinherd-node-linux-amd64":           []byte("node amd64 " + version),
		"kinherd-node-darwin-arm64":          []byte("node mac arm64 " + version),
		"kinherd-node-darwin-amd64":          []byte("node mac amd64 " + version),
		"libtensorflowlite_c-linux-amd64.so": []byte("tflite amd64"),
		"app-litert2-release.apk":            []byte("PK apk " + version),
		"install.sh":                         []byte("#!/bin/sh\necho hi\n"),
	}
	var names []string
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	var sums strings.Builder
	for _, n := range names {
		sum := sha256.Sum256(files[n])
		fmt.Fprintf(&sums, "%s  %s\n", hex.EncodeToString(sum[:]), n)
	}
	files[SumsName] = []byte(sums.String())
	for n, b := range files {
		if err := os.WriteFile(filepath.Join(dir, n), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := Generate(dir, GenerateOptions{Release: release, Version: version, VersionCode: 1000, PublishedAt: time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ManifestName), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, k := range sumsKeys {
		k := k
		if _, err := SignSumsDir(dir, func(r string, s []byte) (signing.Signature, error) { return signing.SignSums(r, s, k) }, true); err != nil {
			t.Fatal(err)
		}
	}
	raw, _ = os.ReadFile(filepath.Join(dir, ManifestName))
	v, _ := signing.Decode(raw)
	doc := v.(map[string]any)
	if _, err := signing.Sign(doc, key); err != nil {
		t.Fatal(err)
	}
	c, _ := signing.Canonical(doc)
	if err := os.WriteFile(filepath.Join(dir, ManifestName), c, 0o644); err != nil {
		t.Fatal(err)
	}
	out := map[string][]byte{}
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		out[e.Name()], _ = os.ReadFile(filepath.Join(dir, e.Name()))
	}
	return dir, out
}

func TestSignedSumsUpload(t *testing.T) {
	s, priv := newStore(t)
	_, files := SignedFixture(t, priv, []ed25519.PrivateKey{priv}, "node-v0.2.0", "0.2.0")
	r, err := upload(t, s, files, "node-v0.2.0", false)
	if err != nil {
		t.Fatal(err)
	}
	a, ok := r.Artifact(SumsSigName)
	if !ok || a.Kind != "signature" || a.URL != "/downloads/node-v0.2.0/SHA256SUMS.sig" {
		t.Fatalf("SHA256SUMS.sig = %+v", a)
	}
	f, _, _, err := s.Open("node-v0.2.0", SumsSigName)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	m, _, _ := Parse(files[ManifestName])
	if kids, err := VerifySums(signing.NewKeyring(priv.Public().(ed25519.PublicKey)), m, files[SumsName], files[SumsSigName]); err != nil || len(kids) != 1 {
		t.Fatal(kids, err)
	}
}

func TestSignedSumsRefusals(t *testing.T) {
	s, priv := newStore(t)
	_, other, _ := signing.GenerateKey()
	resign := func(f map[string][]byte) map[string][]byte {
		// release.json re-listed and re-signed by the trusted key, so only the SHA256SUMS check can refuse it
		dir := t.TempDir()
		for n, b := range f {
			os.WriteFile(filepath.Join(dir, n), b, 0o644)
		}
		m, _, _ := Parse(f[ManifestName])
		for i, a := range m.Artifacts {
			sum, n, _ := hashFile(filepath.Join(dir, a.Name))
			m.Artifacts[i].SHA256, m.Artifacts[i].Size = sum, n
		}
		b, _ := jsonDoc(m)
		if _, err := signing.Sign(b, priv); err != nil {
			t.Fatal(err)
		}
		c, _ := signing.Canonical(b)
		f[ManifestName] = c
		return f
	}
	cases := map[string]func() map[string][]byte{
		"sums signed by an untrusted key": func() map[string][]byte {
			_, f := SignedFixture(t, priv, []ed25519.PrivateKey{other}, "node-v1.0.0", "1.0.0")
			return f
		},
		"sums of another release": func() map[string][]byte {
			_, f := SignedFixture(t, priv, []ed25519.PrivateKey{priv}, "node-v1.0.0", "1.0.0")
			_, old := SignedFixture(t, priv, []ed25519.PrivateKey{priv}, "node-v0.9.0", "0.9.0")
			f[SumsSigName] = old[SumsSigName]
			return resign(f)
		},
		"sums tampered after signing": func() map[string][]byte {
			_, f := SignedFixture(t, priv, []ed25519.PrivateKey{priv}, "node-v1.0.0", "1.0.0")
			f[SumsName] = append(f[SumsName], []byte(strings.Repeat("0", 64)+"  extra\n")...)
			return resign(f)
		},
		"sums disagree with the manifest": func() map[string][]byte {
			_, f := SignedFixture(t, priv, []ed25519.PrivateKey{priv}, "node-v1.0.0", "1.0.0")
			f["install.sh"] = []byte("#!/bin/sh\necho evil\n") // the manifest is re-signed over it, SHA256SUMS is not
			return resign(f)
		},
		"signature without sums": func() map[string][]byte {
			_, f := SignedFixture(t, priv, []ed25519.PrivateKey{priv}, "node-v1.0.0", "1.0.0")
			delete(f, SumsName)
			m, _, _ := Parse(f[ManifestName])
			var arts []Artifact
			for _, a := range m.Artifacts {
				if a.Name != SumsName {
					arts = append(arts, a)
				}
			}
			m.Artifacts = arts
			b, _ := jsonDoc(m)
			signing.Sign(b, priv)
			f[ManifestName], _ = signing.Canonical(b)
			return f
		},
	}
	for name, mk := range cases {
		if _, err := upload(t, s, mk(), "node-v1.0.0", false); err == nil {
			t.Errorf("%s: accepted", name)
		} else if !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v (want ErrInvalid)", name, err)
		}
	}
}

// During a key rotation the hub trusts {dev, prod}: a release whose SHA256SUMS is signed by dev, prod or both is
// accepted; one signed by neither is not.
func TestSignedSumsRotation(t *testing.T) {
	devPub, dev, _ := signing.GenerateKey()
	prodPub, prod, _ := signing.GenerateKey()
	_, other, _ := signing.GenerateKey()
	for i, c := range []struct {
		sums []ed25519.PrivateKey
		ok   bool
	}{{[]ed25519.PrivateKey{dev}, true}, {[]ed25519.PrivateKey{prod}, true}, {[]ed25519.PrivateKey{dev, prod}, true}, {[]ed25519.PrivateKey{other}, false},
		{[]ed25519.PrivateKey{other, prod}, true}} {
		s, err := New(t.TempDir(), signing.NewKeyring(devPub, prodPub), 1<<20, 4<<20)
		if err != nil {
			t.Fatal(err)
		}
		_, f := SignedFixture(t, prod, c.sums, "node-v1.0.0", "1.0.0")
		if _, err := upload(t, s, f, "", false); c.ok != (err == nil) {
			t.Errorf("case %d: %v", i, err)
		}
	}
}

func TestSignSumsDirRefusesMismatch(t *testing.T) {
	_, priv, _ := signing.GenerateKey()
	dir, _ := SignedFixture(t, priv, nil, "node-v1.0.0", "1.0.0")
	os.WriteFile(filepath.Join(dir, "install.sh"), []byte("changed"), 0o644)
	sign := func(r string, s []byte) (signing.Signature, error) { return signing.SignSums(r, s, priv) }
	if _, err := SignSumsDir(dir, sign, false); err == nil {
		t.Fatal("signed SHA256SUMS of a directory whose files do not match")
	}
	dir, _ = SignedFixture(t, priv, nil, "node-v1.0.0", "1.0.0")
	changed, err := SignSumsDir(dir, sign, false)
	if err != nil || !changed {
		t.Fatal(changed, err)
	}
	if changed, err = SignSumsDir(dir, sign, false); err != nil || changed {
		t.Fatalf("signing again with the same key changed release.json: %v %v", changed, err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, ManifestName))
	if _, doc, _ := Parse(b); doc[signing.SignatureField] != nil {
		t.Fatal("release.json kept a signature that no longer covers it")
	}
}

func TestParseSums(t *testing.T) {
	h := strings.Repeat("ab", 32)
	if m, err := ParseSums([]byte(h + "  a\n" + h + " *b.so\n")); err != nil || m["a"] != h || m["b.so"] != h {
		t.Fatal(m, err)
	}
	for _, bad := range []string{"", h + "  a", h + "  a\n" + h + "  a\n", h + "  ../a\n", strings.ToUpper(h) + "  a\n", h + "\ta\n"} {
		if _, err := ParseSums([]byte(bad)); err == nil {
			t.Errorf("parsed %q", bad)
		}
	}
}

func jsonDoc(m *Manifest) (map[string]any, error) {
	b, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	v, err := signing.Decode(b)
	if err != nil {
		return nil, err
	}
	return v.(map[string]any), nil
}

// Files changed on /data after the upload: install.sh (same size) is refused by ReadVerified, and a release.json
// replaced on disk is verified again instead of being served from the cache.
func TestStoredFilesReverified(t *testing.T) {
	s, priv := newStore(t)
	_, files := SignedFixture(t, priv, []ed25519.PrivateKey{priv}, "node-v0.2.0", "0.2.0")
	if _, err := upload(t, s, files, "node-v0.2.0", false); err != nil {
		t.Fatal(err)
	}
	b, _, err := s.ReadVerified("node-v0.2.0", "install.sh", 1<<20)
	if err != nil || string(b) != string(files["install.sh"]) {
		t.Fatalf("ReadVerified: %v %q", err, b)
	}
	if _, _, err := s.ReadVerified("node-v0.2.0", "install.sh", 4); err == nil {
		t.Fatal("read past the limit")
	}
	if _, _, err := s.ReadVerified("node-v0.2.0", "nope.sh", 1<<20); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unlisted file: %v", err)
	}
	p := filepath.Join(s.dir, "node-v0.2.0", "install.sh")
	evil := []byte(strings.Repeat("#", len(files["install.sh"])-1) + "\n")
	if err := os.WriteFile(p, evil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ReadVerified("node-v0.2.0", "install.sh", 1<<20); !errors.Is(err, ErrTampered) {
		t.Fatalf("tampered install.sh: %v", err)
	}
	os.Remove(p)
	if err := os.Symlink("/etc/hosts", p); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ReadVerified("node-v0.2.0", "install.sh", 1<<20); err == nil {
		t.Fatal("symlinked install.sh read")
	}

	// release.json replaced on disk by one signed with a key the hub does not trust
	if _, err := s.Get("node-v0.2.0"); err != nil {
		t.Fatal(err)
	}
	_, other, _ := signing.GenerateKey()
	_, bad := SignedFixture(t, other, []ed25519.PrivateKey{other}, "node-v0.2.0", "0.2.0")
	mp := filepath.Join(s.dir, "node-v0.2.0", ManifestName)
	if err := os.WriteFile(mp, bad[ManifestName], 0o644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Hour)
	os.Chtimes(mp, future, future)
	if _, err := s.Get("node-v0.2.0"); err == nil {
		t.Fatal("a release.json replaced on disk was served from the cache")
	}
	if _, err := s.Latest("stable"); err == nil {
		t.Fatal("Latest served a release whose manifest no longer verifies")
	}
}
