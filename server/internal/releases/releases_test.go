// SPDX-License-Identifier: Apache-2.0

package releases

import (
	"archive/tar"
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/signing"
)

// Fixture writes a small release into a new directory and signs its manifest with priv (unsigned when nil).
func Fixture(t testing.TB, priv ed25519.PrivateKey, release, version string, edit func(doc map[string]any)) (string, map[string][]byte) {
	t.Helper()
	dir := t.TempDir()
	files := map[string][]byte{
		"kinherd-node-linux-amd64":           []byte("node amd64 " + version),
		"kinherd-node-linux-arm64":           []byte("node arm64 " + version),
		"libtensorflowlite_c-linux-amd64.so": []byte("tflite amd64"),
		"app-litert2-release.apk":            []byte("PK apk " + version),
		"install.sh":                         []byte("#!/bin/sh\nHUB_DEFAULT=''\nHUB_CERT_DEFAULT=''\nPUBLISHER_DEFAULT=''\nRELEASE_DEFAULT=''\nRELEASE_URL_DEFAULT=''\necho hi\n"),
		"SHA256SUMS":                         []byte("sums\n"),
	}
	for n, b := range files {
		if err := os.WriteFile(filepath.Join(dir, n), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := Generate(dir, GenerateOptions{Release: release, Version: version, VersionCode: 1000, Notes: "test release",
		PublishedAt: time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	v, _ := signing.Decode(raw)
	doc := v.(map[string]any)
	if edit != nil {
		edit(doc)
	}
	if priv != nil {
		if _, err := signing.Sign(doc, priv); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := json.MarshalIndent(doc, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, ManifestName), b, 0o644); err != nil {
		t.Fatal(err)
	}
	files[ManifestName] = b
	return dir, files
}

func newStore(t *testing.T) (*Store, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, _ := signing.GenerateKey()
	s, err := New(t.TempDir(), signing.NewKeyring(pub), 1<<20, 4<<20)
	if err != nil {
		t.Fatal(err)
	}
	return s, priv
}

func upload(t *testing.T, s *Store, files map[string][]byte, name string, latest bool) (*Release, error) {
	t.Helper()
	u, err := s.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for n, b := range files {
		if err := u.Add(n, bytes.NewReader(b)); err != nil {
			u.Abort()
			return nil, err
		}
	}
	return u.CommitNamed(name, false, latest)
}

func TestUploadAndServe(t *testing.T) {
	s, priv := newStore(t)
	_, files := Fixture(t, priv, "node-v0.1.0", "0.1.0", nil)
	r, err := upload(t, s, files, "node-v0.1.0", false)
	if err != nil {
		t.Fatal(err)
	}
	if r.Version != "0.1.0" || r.Channel != "stable" || len(r.Artifacts) != 6 {
		t.Fatalf("release = %+v", r.Manifest)
	}
	apk, _ := r.Artifact("app-litert2-release.apk")
	if apk.Kind != "apk" || apk.Platform != "android-litert2" || apk.BuildType != "release" || apk.VersionCode != 1000 ||
		apk.URL != "/downloads/node-v0.1.0/app-litert2-release.apk" {
		t.Fatalf("apk = %+v", apk)
	}
	if l, err := s.Latest("stable"); err != nil || l.Release != "node-v0.1.0" || !bytes.Equal(l.Raw(), files[ManifestName]) {
		t.Fatalf("latest = %v %v", l, err)
	}
	f, a, _, err := s.Open("node-v0.1.0", "kinherd-node-linux-amd64")
	if err != nil || a.Kind != "node" {
		t.Fatal(err)
	}
	f.Close()
	for _, bad := range [][2]string{{"node-v0.1.0", "../channels.json"}, {"node-v0.1.0", ".index.json"}, {"..", "channels.json"},
		{"node-v0.1.0", "nope"}, {"node-v9", "install.sh"}, {".tmp", "x"}} {
		if _, _, _, err := s.Open(bad[0], bad[1]); err == nil {
			t.Errorf("Open(%q, %q) served", bad[0], bad[1])
		}
	}
	// a symlink planted in the store is never followed
	p := filepath.Join(s.Dir(), "node-v0.1.0", "SHA256SUMS")
	os.Remove(p)
	if err := os.Symlink("/etc/passwd", p); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.Open("node-v0.1.0", "SHA256SUMS"); err == nil {
		t.Fatal("symlink served")
	}
	if _, err := upload(t, s, files, "node-v0.1.0", false); !errors.Is(err, ErrExists) {
		t.Fatalf("second upload: %v", err)
	}
}

func TestUploadRefusals(t *testing.T) {
	s, priv := newStore(t)
	_, other, _ := signing.GenerateKey()
	cases := map[string]func() map[string][]byte{
		"unsigned": func() map[string][]byte { _, f := Fixture(t, nil, "node-v1.0.0", "1.0.0", nil); return f },
		"untrusted key": func() map[string][]byte {
			_, f := Fixture(t, other, "node-v1.0.0", "1.0.0", nil)
			return f
		},
		"tampered file": func() map[string][]byte {
			_, f := Fixture(t, priv, "node-v1.0.0", "1.0.0", nil)
			f["kinherd-node-linux-amd64"] = []byte("evil")
			return f
		},
		"tampered manifest": func() map[string][]byte {
			_, f := Fixture(t, priv, "node-v1.0.0", "1.0.0", nil)
			f[ManifestName] = bytes.Replace(f[ManifestName], []byte(`"1.0.0"`), []byte(`"9.0.0"`), 1)
			return f
		},
		"extra file": func() map[string][]byte {
			_, f := Fixture(t, priv, "node-v1.0.0", "1.0.0", nil)
			f["extra"] = []byte("x")
			return f
		},
		"missing file": func() map[string][]byte {
			_, f := Fixture(t, priv, "node-v1.0.0", "1.0.0", nil)
			delete(f, "install.sh")
			return f
		},
		"no manifest": func() map[string][]byte {
			_, f := Fixture(t, priv, "node-v1.0.0", "1.0.0", nil)
			delete(f, ManifestName)
			return f
		},
		"wrong url": func() map[string][]byte {
			_, f := Fixture(t, priv, "node-v1.0.0", "1.0.0", func(d map[string]any) {
				d["artifacts"].([]any)[0].(map[string]any)["url"] = "https://evil.example/x"
			})
			return f
		},
		"unknown field": func() map[string][]byte {
			_, f := Fixture(t, priv, "node-v1.0.0", "1.0.0", func(d map[string]any) { d["exec"] = "rm -rf /" })
			return f
		},
	}
	for name, mk := range cases {
		if _, err := upload(t, s, mk(), "node-v1.0.0", false); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	_, f := Fixture(t, priv, "node-v1.0.0", "1.0.0", nil)
	if _, err := upload(t, s, f, "node-v2.0.0", false); err == nil || !strings.Contains(err.Error(), "uploaded as") {
		t.Errorf("name mismatch: %v", err)
	}
	if l, _ := s.List(); len(l) != 0 {
		t.Fatalf("refused uploads left releases: %d", len(l))
	}
	if ents, _ := os.ReadDir(filepath.Join(s.Dir(), ".tmp")); len(ents) != 0 {
		t.Fatalf("staging not cleaned: %d", len(ents))
	}
}

// As in the package store: a replace that fails or is cut off keeps the old release.
func TestReplaceKeepsTheOldRelease(t *testing.T) {
	s, priv := newStore(t)
	const name = "node-v0.1.0"
	_, files := Fixture(t, priv, name, "0.1.0", nil)
	if _, err := upload(t, s, files, name, false); err != nil {
		t.Fatal(err)
	}
	dst, old := filepath.Join(s.dir, name), filepath.Join(s.dir, ".tmp", "old@"+name)
	if err := swap(filepath.Join(s.dir, ".tmp", "gone"), dst, old); err == nil {
		t.Fatal("a missing new release was moved")
	}
	if _, err := s.Get(name); err != nil {
		t.Fatalf("after the failed replace: %v", err)
	}
	if err := os.Rename(dst, old); err != nil { // the hub stopped here
		t.Fatal(err)
	}
	s, err := New(s.dir, s.keys, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(name); err != nil {
		t.Fatalf("after the next start: %v", err)
	}
}

func TestSizeLimits(t *testing.T) {
	pub, priv, _ := signing.GenerateKey()
	s, _ := New(t.TempDir(), signing.NewKeyring(pub), 16, 1<<20)
	_, f := Fixture(t, priv, "node-v1.0.0", "1.0.0", nil)
	if _, err := upload(t, s, f, "", false); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("per-file limit: %v", err)
	}
}

func TestChannelPointer(t *testing.T) {
	s, priv := newStore(t)
	for _, v := range []string{"0.2.0", "0.1.0", "0.3.0-rc.1"} {
		_, f := Fixture(t, priv, "node-v"+v, v, nil)
		if _, err := upload(t, s, f, "", false); err != nil {
			t.Fatal(err)
		}
	}
	if l, _ := s.Latest("stable"); l.Version != "0.3.0-rc.1" {
		t.Fatalf("latest %s", l.Version)
	}
	if err := s.SetLatest("stable", "node-v0.1.0"); err != nil {
		t.Fatal(err)
	}
	if l, _ := s.Latest("stable"); l.Version != "0.1.0" {
		t.Fatalf("after SetLatest %s", l.Version)
	}
	_, f := Fixture(t, priv, "node-v0.0.9", "0.0.9", nil)
	if _, err := upload(t, s, f, "", true); err != nil {
		t.Fatal(err)
	}
	if l, _ := s.Latest("stable"); l.Version != "0.0.9" {
		t.Fatalf("latest=1: %s", l.Version)
	}
	if err := s.Delete("node-v0.0.9"); err != nil {
		t.Fatal(err)
	}
	if l, _ := s.Latest("stable"); l.Version != "0.3.0-rc.1" {
		t.Fatalf("after delete: %s", l.Version)
	}
	_, f = Fixture(t, priv, "beta-1", "0.9.0", func(d map[string]any) { d["channel"] = "beta" })
	if _, err := upload(t, s, f, "", false); err != nil {
		t.Fatal(err)
	}
	if l, _ := s.Latest("beta"); l.Release != "beta-1" {
		t.Fatal("beta channel")
	}
	if l, _ := s.Latest("stable"); l.Version != "0.3.0-rc.1" {
		t.Fatal("beta moved stable")
	}
	if err := s.SetLatest("stable", "beta-1"); err == nil {
		t.Fatal("cross-channel SetLatest")
	}
}

func TestArchive(t *testing.T) {
	s, priv := newStore(t)
	_, files := Fixture(t, priv, "node-v0.1.0", "0.1.0", nil)
	mk := func(prefix string, extra func(tw *tar.Writer)) []byte {
		var b bytes.Buffer
		tw := tar.NewWriter(&b)
		for n, c := range files {
			tw.WriteHeader(&tar.Header{Name: prefix + n, Mode: 0o644, Size: int64(len(c)), Typeflag: tar.TypeReg})
			tw.Write(c)
		}
		if extra != nil {
			extra(tw)
		}
		tw.Close()
		return b.Bytes()
	}
	try := func(b []byte) error {
		u, _ := s.Begin()
		if err := u.AddArchive(bytes.NewReader(b)); err != nil {
			u.Abort()
			return err
		}
		_, err := u.CommitNamed("", true, false)
		return err
	}
	if err := try(mk("node-v0.1.0/", nil)); err != nil {
		t.Fatal(err)
	}
	if err := try(mk("", nil)); err != nil {
		t.Fatal(err)
	}
	if err := try(mk("", func(tw *tar.Writer) {
		tw.WriteHeader(&tar.Header{Name: "evil", Linkname: "/etc/passwd", Typeflag: tar.TypeSymlink})
	})); err == nil {
		t.Fatal("symlink entry accepted")
	}
	if err := try(mk("a/", func(tw *tar.Writer) {
		tw.WriteHeader(&tar.Header{Name: "a/b/c", Size: 1, Typeflag: tar.TypeReg})
		tw.Write([]byte("x"))
	})); err == nil {
		t.Fatal("nested entry accepted")
	}
	if err := try([]byte("not an archive")); err == nil {
		t.Fatal("garbage accepted")
	}
}

func TestTemplateInstaller(t *testing.T) {
	_, files := Fixture(t, nil, "node-v0.1.0", "0.1.0", nil)
	out, err := TemplateInstaller(files["install.sh"], InstallerDefaults{Hub: "https://192.168.20.20:8443", CertSHA256: strings.Repeat("ab", 32),
		Publishers: []string{"0123456789abcdef"}, Release: "node-v0.1.0", ReleaseURL: "https://192.168.20.20:8443/downloads/node-v0.1.0"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"HUB_DEFAULT='https://192.168.20.20:8443'", "PUBLISHER_DEFAULT='0123456789abcdef'",
		"RELEASE_URL_DEFAULT='https://192.168.20.20:8443/downloads/node-v0.1.0'", "echo hi"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("missing %s in\n%s", want, out)
		}
	}
	for _, evil := range []string{"https://x'$(id)'", "https://a b", "file:///etc", "https://x/`id`"} {
		if _, err := TemplateInstaller(files["install.sh"], InstallerDefaults{Hub: evil}); err == nil {
			t.Errorf("hub %q templated", evil)
		}
	}
	old, err := TemplateInstaller([]byte("#!/bin/sh\nset -eu\necho old\n"), InstallerDefaults{Hub: "https://ai.example.org", Publishers: []string{"0123456789abcdef", "fedcba9876543210"},
		ReleaseURL: "https://ai.example.org/downloads/node-v0.1.0"})
	if err != nil || !strings.HasPrefix(string(old), "#!/bin/sh\n") || !strings.Contains(string(old), `: "${AIGW_HUB:=https://ai.example.org}"; export AIGW_HUB`) ||
		!strings.Contains(string(old), `AIGW_PUBLISHER:=0123456789abcdef,fedcba9876543210`) || !strings.HasSuffix(string(old), "set -eu\necho old\n") {
		t.Errorf("pre-placeholder installer: %v\n%s", err, old)
	}
	// the publisher keys, for SHA256SUMS.sig (an optional placeholder: installers without it still work)
	pub, _, _ := signing.GenerateKey()
	kid, b64 := signing.KeyID(pub), signing.EncodePublic(pub)
	withKeys := append([]byte(nil), files["install.sh"]...)
	withKeys = append(withKeys, []byte("PUBLISHER_KEYS_DEFAULT=''\n")...)
	out, err = TemplateInstaller(withKeys, InstallerDefaults{Hub: "https://ai.example.org", PublisherKeys: map[string]string{kid: b64}})
	if err != nil || !strings.Contains(string(out), "PUBLISHER_KEYS_DEFAULT='"+kid+"="+b64+"'\n") {
		t.Errorf("publisher keys: %v\n%s", err, out)
	}
	for _, evil := range []map[string]string{{kid: b64 + "'$(id)'"}, {"0123456789abcdef": b64}, {kid + "'": b64}} {
		if _, err := TemplateInstaller(withKeys, InstallerDefaults{PublisherKeys: evil}); err == nil {
			t.Errorf("publisher keys %q templated", evil)
		}
	}
	if _, err := TemplateInstaller([]byte("#!/bin/sh\nHUB_DEFAULT=''\n"), InstallerDefaults{}); err == nil {
		t.Error("script with some placeholders templated")
	}
	if _, err := TemplateInstaller([]byte("echo no shebang\n"), InstallerDefaults{}); err == nil {
		t.Error("script without #! templated")
	}
}

func TestCompareVersions(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{{"0.1.0", "0.1.0", 0}, {"0.1.1", "0.1.0", 1}, {"0.10.0", "0.9.9", 1}, {"1.0.0-rc.1", "1.0.0", -1}, {"1.0.0", "1.0.0-rc.1", 1},
		{"v1.2.3", "1.2.3", 0}, {"garbage", "0.0.1", -1}, {"0.1.0-rc.2", "0.1.0-rc.1", 1}} {
		if got := CompareVersions(c.a, c.b); got != c.want {
			t.Errorf("CompareVersions(%s, %s) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

// F3: an empty pre-release or a signed part does not parse, so it sorts before every release instead of comparing
// equal to one. The lenient forms the node's own version may use ("v" prefix, leading zeros) still parse. The node
// (internal/update) and the hub (internal/releases) share this table.
func TestCompareLooseForms(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"1.2.3-", "1.2.3", -1}, {"1.2.3-", "0.0.0", -1}, {"+1.2.3", "0.0.0", -1}, {"1.+2.3", "0.0.0", -1},
		{"1.2.+3", "0.0.0", -1}, {"1.-0.3", "0.0.0", -1}, {"1..3", "0.0.0", -1}, {"0.0.0", "1.2.3-", 1},
		{"v1.2.3", "1.2.3", 0}, {"01.2.3", "1.2.3", 0}, {"1.2.3-rc.1", "1.2.3", -1}, {"1.2.3-0", "1.2.3-", 1},
	} {
		if got := CompareVersions(c.a, c.b); got != c.want {
			t.Errorf("CompareVersions(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}
