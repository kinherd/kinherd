// SPDX-License-Identifier: Apache-2.0

package server

import (
	"archive/tar"
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/releases"
	"kinherd.dev/hub/server/internal/signing"
)

// releaseTar is a signed release (as a tar) of version v, without the files named in without.
func releaseTar(t *testing.T, priv ed25519.PrivateKey, name, v string, tamper bool, without ...string) []byte {
	t.Helper()
	dir := t.TempDir()
	files := map[string][]byte{
		"kinherd-node-linux-amd64": bytes.Repeat([]byte("N"), 100000),
		macNode:                    []byte("mac node " + v),
		"app-litert2-release.apk":  []byte("PK apk " + v),
		"install.sh":               []byte("#!/bin/sh\nHUB_DEFAULT=''\nHUB_CERT_DEFAULT=''\nPUBLISHER_DEFAULT=''\nRELEASE_DEFAULT=''\nRELEASE_URL_DEFAULT=''\nPUBLISHER_KEYS_DEFAULT=''\necho installing\n"),
		"SHA256SUMS":               []byte("sums\n"),
	}
	for _, n := range without {
		delete(files, n)
	}
	for n, b := range files {
		os.WriteFile(filepath.Join(dir, n), b, 0o644)
	}
	raw, err := releases.Generate(dir, releases.GenerateOptions{Release: name, Version: v, VersionCode: 7, Notes: "n"})
	if err != nil {
		t.Fatal(err)
	}
	d, _ := signing.Decode(raw)
	doc := d.(map[string]any)
	signing.Sign(doc, priv)
	files[releases.ManifestName], _ = json.Marshal(doc)
	if tamper {
		files["kinherd-node-linux-amd64"] = []byte("evil")
	}
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for n, c := range files {
		tw.WriteHeader(&tar.Header{Name: name + "/" + n, Mode: 0o644, Size: int64(len(c)), Typeflag: tar.TypeReg})
		tw.Write(c)
	}
	tw.Close()
	return b.Bytes()
}

func releaseEnv(t *testing.T, mut func(*config.Config)) (*env, ed25519.PrivateKey) {
	pub, priv, _ := signing.GenerateKey()
	e := newEnv(t, func(c *config.Config) {
		c.PublisherKeys = []ed25519.PublicKey{pub}
		c.PublicBase = "https://ai.example.org"
		if mut != nil {
			mut(c)
		}
	})
	return e, priv
}

func TestReleaseUploadAndDownloads(t *testing.T) {
	e, priv := releaseEnv(t, nil)
	// nothing yet
	if r := e.do("GET", "/updates/manifest.json", "", nil); r.status != 404 {
		t.Fatalf("manifest before upload: %d", r.status)
	}
	if r := e.do("GET", "/install.sh", "", nil); r.status != 404 {
		t.Fatalf("install.sh before upload: %d", r.status)
	}
	body := releaseTar(t, priv, "node-v0.1.0", "0.1.0", false)
	// admin key only
	if r := e.do("POST", "/v1/admin/releases/node-v0.1.0", e.key("c", "client", nil, 0), body); r.status != 403 {
		t.Fatalf("client key upload: %d", r.status)
	}
	if r := e.do("POST", "/v1/admin/releases/node-v0.1.0", "", body); r.status != 401 {
		t.Fatalf("anonymous upload: %d", r.status)
	}
	if r := e.do("POST", "/v1/admin/releases/node-v0.1.0", adminKey, releaseTar(t, priv, "node-v0.1.0", "0.1.0", true)); r.status != 400 {
		t.Fatalf("tampered upload: %d %s", r.status, r.body)
	}
	_, other, _ := signing.GenerateKey()
	if r := e.do("POST", "/v1/admin/releases/node-v0.1.0", adminKey, releaseTar(t, other, "node-v0.1.0", "0.1.0", false)); r.status != 403 {
		t.Fatalf("untrusted signer: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/v1/admin/releases/node-v0.2.0", adminKey, body); r.status != 400 {
		t.Fatalf("name mismatch: %d", r.status)
	}
	if r := e.do("POST", "/v1/admin/releases/node-v0.1.0", adminKey, body); r.status != 201 {
		t.Fatalf("upload: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/v1/admin/releases/node-v0.1.0", adminKey, body); r.status != 409 {
		t.Fatalf("re-upload: %d", r.status)
	}
	if r := e.do("POST", "/v1/admin/releases/node-v0.1.0?replace=1", adminKey, body); r.status != 201 {
		t.Fatalf("replace: %d", r.status)
	}

	// the signed manifest, verbatim
	r := e.do("GET", "/updates/manifest.json", "", nil)
	if r.status != 200 || r.header.Get("Cache-Control") != "public, max-age=300" || r.header.Get("ETag") == "" {
		t.Fatalf("manifest: %d %v", r.status, r.header)
	}
	m, kid, err := releases.Verify(signing.NewKeyring(priv.Public().(ed25519.PublicKey)), r.body)
	if err != nil || kid == "" || m.Version != "0.1.0" {
		t.Fatalf("served manifest does not verify: %v", err)
	}
	if r2 := e.do("GET", "/updates/manifest.json", "", nil, "If-None-Match", r.header.Get("ETag")); r2.status != 304 {
		t.Fatalf("conditional manifest: %d", r2.status)
	}
	if r := e.do("GET", "/updates/manifest.json?channel=beta", "", nil); r.status != 404 {
		t.Fatalf("beta: %d", r.status)
	}

	// files: content type, immutable caching, ETag, Range
	apk := e.do("GET", "/downloads/node-v0.1.0/app-litert2-release.apk", "", nil)
	if apk.status != 200 || apk.header.Get("Content-Type") != "application/vnd.android.package-archive" || string(apk.body) != "PK apk 0.1.0" ||
		!strings.Contains(apk.header.Get("Cache-Control"), "immutable") {
		t.Fatalf("apk: %d %v", apk.status, apk.header)
	}
	a, _ := m.Artifact("kinherd-node-linux-amd64")
	rg := e.do("GET", a.URL, "", nil, "Range", "bytes=10-19")
	if rg.status != 206 || len(rg.body) != 10 || rg.header.Get("ETag") != `"`+a.SHA256+`"` {
		t.Fatalf("range: %d %d %v", rg.status, len(rg.body), rg.header)
	}
	if r := e.do("HEAD", a.URL, "", nil); r.status != 200 || r.header.Get("Content-Length") != "100000" {
		t.Fatalf("HEAD: %d %v", r.status, r.header)
	}
	if r := e.do("GET", "/downloads/node-v0.1.0/release.json", "", nil); r.status != 200 {
		t.Fatalf("release.json: %d", r.status)
	}
	// nothing else from the data volume, no listings
	for _, p := range []string{"/downloads/", "/downloads/node-v0.1.0", "/downloads/node-v0.1.0/", "/downloads/channels.json",
		"/downloads/node-v0.1.0/.index.json", "/downloads/node-v0.1.0/../channels.json", "/downloads/%2e%2e/hub.db",
		"/downloads/node-v0.1.0/x/y", "/downloads/.tmp/x", "/updates/", "/updates/channels.json", "/downloads/node-v0.1.0/nope"} {
		if r := e.do("GET", p, "", nil); r.status == 200 {
			t.Errorf("%s served (%d)", p, r.status)
		}
	}
	if r := e.do("POST", a.URL, "", nil); r.status != 405 {
		t.Errorf("POST download: %d", r.status)
	}

	// install.sh defaults to this hub
	is := e.do("GET", "/install.sh", "", nil)
	kidOf := signing.KeyID(priv.Public().(ed25519.PublicKey))
	if is.status != 200 || !strings.Contains(string(is.body), "HUB_DEFAULT='https://ai.example.org'") ||
		!strings.Contains(string(is.body), "RELEASE_URL_DEFAULT='https://ai.example.org/downloads/node-v0.1.0'") ||
		!strings.Contains(string(is.body), kidOf) || is.header.Get("Cache-Control") != "no-cache" ||
		!strings.Contains(string(is.body), kidOf+"="+signing.EncodePublic(priv.Public().(ed25519.PublicKey))) {
		t.Fatalf("install.sh: %d %s", is.status, is.body)
	}

	// a newer release moves the channel; admin list, delete falls back
	if r := e.do("POST", "/v1/admin/releases/node-v0.2.0", adminKey, releaseTar(t, priv, "node-v0.2.0", "0.2.0", false)); r.status != 201 {
		t.Fatalf("0.2.0: %d %s", r.status, r.body)
	}
	if m := e.do("GET", "/updates/manifest.json", "", nil); !strings.Contains(string(m.body), `"0.2.0"`) {
		t.Fatal("channel did not move to 0.2.0")
	}
	if r := e.do("POST", "/v1/admin/releases/node-v0.1.0/latest", adminKey, nil); r.status != 200 {
		t.Fatalf("promote: %d", r.status)
	}
	if m := e.do("GET", "/updates/manifest.json", "", nil); !strings.Contains(string(m.body), `"0.1.0"`) {
		t.Fatal("channel not rolled back to 0.1.0")
	}
	lst := e.do("GET", "/v1/admin/releases", adminKey, nil).json(t)
	if len(lst["releases"].([]any)) != 2 {
		t.Fatalf("list: %v", lst)
	}
	if r := e.do("DELETE", "/v1/admin/releases/node-v0.1.0", adminKey, nil); r.status != 200 {
		t.Fatalf("delete: %d", r.status)
	}
	if m := e.do("GET", "/updates/manifest.json", "", nil); !strings.Contains(string(m.body), `"0.2.0"`) {
		t.Fatal("delete did not fall back to 0.2.0")
	}
	if r := e.do("GET", a.URL, "", nil); r.status != 404 {
		t.Fatalf("deleted release still served: %d", r.status)
	}
}

func TestReleaseRateLimit(t *testing.T) {
	e, priv := releaseEnv(t, func(c *config.Config) { c.Releases.DownloadsPer10Min = 3 })
	e.do("POST", "/v1/admin/releases/node-v0.1.0", adminKey, releaseTar(t, priv, "node-v0.1.0", "0.1.0", false))
	var last resp
	for i := 0; i < 4; i++ {
		last = e.do("GET", "/downloads/node-v0.1.0/SHA256SUMS", "", nil)
	}
	if last.status != 429 || last.header.Get("Retry-After") == "" {
		t.Fatalf("4th download: %d", last.status)
	}
	if r := e.do("GET", "/updates/manifest.json", "", nil); r.status != 200 {
		t.Fatalf("manifest has its own budget: %d", r.status)
	}
}

func TestReleasesOnLANListener(t *testing.T) {
	pin := strings.Repeat("cd", 32)
	e, priv := releaseEnv(t, func(c *config.Config) {
		c.LAN.URLs = []string{"wss://192.168.20.20:8443/v1/nodes/connect"}
		c.LAN.CertSha256 = pin
	})
	e.do("POST", "/v1/admin/releases/node-v0.1.0", adminKey, releaseTar(t, priv, "node-v0.1.0", "0.1.0", false))
	lan := httptest.NewServer(e.srv.LANHandler())
	defer lan.Close()
	get := func(p string) (int, string) {
		req, _ := http.NewRequest("GET", lan.URL+p, nil)
		req.Host = "192.168.20.20:8443"
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var b bytes.Buffer
		b.ReadFrom(res.Body)
		return res.StatusCode, b.String()
	}
	if c, body := get("/install.sh"); c != 200 || !strings.Contains(body, "HUB_DEFAULT='https://192.168.20.20:8443'") ||
		!strings.Contains(body, "HUB_CERT_DEFAULT='"+pin+"'") {
		t.Fatalf("LAN install.sh: %d %s", c, body)
	}
	if c, _ := get("/updates/manifest.json"); c != 200 {
		t.Fatalf("LAN manifest: %d", c)
	}
	if c, _ := get("/downloads/node-v0.1.0/kinherd-node-linux-amd64"); c != 200 {
		t.Fatalf("LAN download: %d", c)
	}
	// the admin API stays off the LAN listener
	req, _ := http.NewRequest("GET", lan.URL+"/v1/admin/releases", nil)
	req.Header.Set("Authorization", "Bearer "+adminKey)
	res, _ := http.DefaultClient.Do(req)
	if res.StatusCode != 404 {
		t.Fatalf("admin on LAN: %d", res.StatusCode)
	}
	_ = time.Second
}

// signedSumsTar is a release as tools/release-to-hub.sh pushes it: SHA256SUMS signed by sumsKey (SHA256SUMS.sig) and
// release.json signed by priv.
func signedSumsTar(t *testing.T, priv, sumsKey ed25519.PrivateKey, name, v string) []byte {
	t.Helper()
	dir := t.TempDir()
	files := map[string][]byte{
		"kinherd-node-linux-amd64": bytes.Repeat([]byte("N"), 1000),
		"install.sh":               []byte("#!/bin/sh\necho installing\n"),
	}
	var sums strings.Builder
	for _, n := range []string{"kinherd-node-linux-amd64", "install.sh"} {
		sum := sha256.Sum256(files[n])
		sums.WriteString(hex.EncodeToString(sum[:]) + "  " + n + "\n")
	}
	files["SHA256SUMS"] = []byte(sums.String())
	for n, b := range files {
		os.WriteFile(filepath.Join(dir, n), b, 0o644)
	}
	raw, err := releases.Generate(dir, releases.GenerateOptions{Release: name, Version: v, Notes: "n"})
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, releases.ManifestName), raw, 0o644)
	if _, err := releases.SignSumsDir(dir, func(r string, s []byte) (signing.Signature, error) { return signing.SignSums(r, s, sumsKey) }, false); err != nil {
		t.Fatal(err)
	}
	raw, _ = os.ReadFile(filepath.Join(dir, releases.ManifestName))
	d, _ := signing.Decode(raw)
	doc := d.(map[string]any)
	signing.Sign(doc, priv)
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		c, _ := os.ReadFile(filepath.Join(dir, e.Name()))
		if e.Name() == releases.ManifestName {
			c, _ = json.Marshal(doc)
		}
		tw.WriteHeader(&tar.Header{Name: e.Name(), Mode: 0o644, Size: int64(len(c)), Typeflag: tar.TypeReg})
		tw.Write(c)
	}
	tw.Close()
	return b.Bytes()
}

func TestReleaseSignedSums(t *testing.T) {
	e, priv := releaseEnv(t, nil)
	_, other, _ := signing.GenerateKey()
	if r := e.do("POST", "/v1/admin/releases/node-v0.3.0", adminKey, signedSumsTar(t, priv, other, "node-v0.3.0", "0.3.0")); r.status != 400 {
		t.Fatalf("SHA256SUMS signed by an untrusted key: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/v1/admin/releases/node-v0.3.0", adminKey, signedSumsTar(t, priv, priv, "node-v0.3.0", "0.3.0")); r.status != 201 {
		t.Fatalf("upload: %d %s", r.status, r.body)
	}
	sums := e.do("GET", "/downloads/node-v0.3.0/SHA256SUMS", "", nil)
	sig := e.do("GET", "/downloads/node-v0.3.0/SHA256SUMS.sig", "", nil)
	if sums.status != 200 || sig.status != 200 {
		t.Fatalf("SHA256SUMS %d, SHA256SUMS.sig %d", sums.status, sig.status)
	}
	kr := signing.NewKeyring(priv.Public().(ed25519.PublicKey))
	if kids, err := kr.VerifySums("node-v0.3.0", sums.body, sig.body); err != nil || len(kids) != 1 {
		t.Fatalf("served SHA256SUMS.sig: %v %v", kids, err)
	}
}

// The hub serves install.sh only while it matches the signed manifest.
func TestInstallScriptReverified(t *testing.T) {
	rdir := t.TempDir()
	e, priv := releaseEnv(t, func(c *config.Config) { c.Releases.Dir = rdir })
	if r := e.do("POST", "/v1/admin/releases/node-v0.3.0", adminKey, signedSumsTar(t, priv, priv, "node-v0.3.0", "0.3.0")); r.status != 201 {
		t.Fatalf("upload: %d %s", r.status, r.body)
	}
	if r := e.do("GET", "/install.sh", "", nil); r.status != 200 {
		t.Fatalf("install.sh: %d %s", r.status, r.body)
	}
	p := filepath.Join(rdir, "node-v0.3.0", "install.sh")
	b, _ := os.ReadFile(p)
	os.WriteFile(p, bytes.Replace(b, []byte("installing"), []byte("rm -rf ~/x"), 1), 0o644)
	if r := e.do("GET", "/install.sh", "", nil); r.status == 200 || strings.Contains(string(r.body), "rm -rf") {
		t.Fatalf("tampered install.sh served: %d %s", r.status, r.body)
	}
}
