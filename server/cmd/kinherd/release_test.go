// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/server"
	"kinherd.dev/hub/server/internal/signing"
	"kinherd.dev/hub/server/internal/store"
)

func TestReleaseManifestSignVerifyPush(t *testing.T) {
	dir := t.TempDir()
	_, _ = aigw(t, "keygen", "-out", dir, "-name", "pub")
	pubKey, _ := signing.ReadPublicFile(filepath.Join(dir, "pub.pub"))
	cfg := config.Default()
	cfg.Name, cfg.AdminKey, cfg.KeyPepper, cfg.DataDir = "cli-hub", "admin-0123456789abcdef0123456789abcdef", "pep", dir
	cfg.PublisherKeys = append(cfg.PublisherKeys, pubKey)
	st, err := store.Open(filepath.Join(dir, "hub.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(cfg, st, server.Build{Version: "t", Commit: "t"})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() { srv.Drain(); ts.Close(); st.Close() })
	t.Setenv("AIGW_ADMIN_KEY", cfg.AdminKey)
	t.Setenv("AIGW_HUB", ts.URL)

	rel := filepath.Join(dir, "rel")
	os.MkdirAll(rel, 0o755)
	for n, c := range map[string]string{"kinherd-node-linux-amd64": "bin", "libtensorflowlite_c-linux-amd64.so": "lib", "app-nnapi-release.apk": "apk",
		"install.sh": "#!/bin/sh\nHUB_DEFAULT=''\nHUB_CERT_DEFAULT=''\nPUBLISHER_DEFAULT=''\nRELEASE_DEFAULT=''\nRELEASE_URL_DEFAULT=''\n",
		"SHA256SUMS": "x", "kinherd-darwin-arm64": "cli", "NOTES.md": "not shipped"} {
		os.WriteFile(filepath.Join(rel, n), []byte(c), 0o644)
	}
	if out, err := aigw(t, "release", "manifest", "-release", "node-v0.3.0", "-version-code", "3000", rel); err != nil || !strings.Contains(out, "version 0.3.0") {
		t.Fatalf("manifest: %v %s", err, out)
	}
	mf := filepath.Join(rel, "release.json")
	if _, err := aigw(t, "release", "push", rel); err == nil || !strings.Contains(err.Error(), "not signed") {
		t.Fatalf("unsigned push: %v", err)
	}
	if out, err := aigw(t, "sign", "-key", filepath.Join(dir, "pub.key"), mf); err != nil {
		t.Fatalf("sign: %v %s", err, out)
	}
	if out, err := aigw(t, "verify", "-pub", filepath.Join(dir, "pub.pub"), mf); err != nil || !strings.Contains(out, "6 files sha256 ok") {
		t.Fatalf("verify: %v %s", err, out)
	}
	if out, err := aigw(t, "release", "push", rel); err != nil || !strings.Contains(out, "stored    node-v0.3.0 0.3.0") || !strings.Contains(out, "stable → node-v0.3.0") {
		t.Fatalf("push: %v %s", err, out)
	}
	if out, err := aigw(t, "release", "list"); err != nil || !strings.Contains(out, "(latest)") {
		t.Fatalf("list: %v %s", err, out)
	}
	res, err := http.Get(ts.URL + "/downloads/node-v0.3.0/app-nnapi-release.apk")
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("download after push: %v %v", err, res)
	}
	res.Body.Close()
	if res, _ := http.Get(ts.URL + "/downloads/node-v0.3.0/NOTES.md"); res.StatusCode != 404 {
		t.Fatalf("NOTES.md served: %d", res.StatusCode)
	}
	// a file changed after signing: sign refuses, verify fails, push refuses before uploading
	os.WriteFile(filepath.Join(rel, "kinherd-node-linux-amd64"), []byte("evil"), 0o644)
	if _, err := aigw(t, "verify", "-pub", filepath.Join(dir, "pub.pub"), mf); err == nil {
		t.Fatal("verify passed a tampered file")
	}
	if _, err := aigw(t, "release", "push", "-replace", rel); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("tampered push: %v", err)
	}
	if _, err := aigw(t, "sign", "-key", filepath.Join(dir, "pub.key"), mf); err == nil {
		t.Fatal("signed a manifest whose files do not match")
	}
}

// The release-to-hub.sh order: real SHA256SUMS → sign-sums (dev, then prod with -append) → sign release.json → push.
func TestReleaseSignedSums(t *testing.T) {
	dir := t.TempDir()
	_, _ = aigw(t, "keygen", "-out", dir, "-name", "dev")
	_, _ = aigw(t, "keygen", "-out", dir, "-name", "prod")
	_, _ = aigw(t, "keygen", "-out", dir, "-name", "other")
	devPub, _ := signing.ReadPublicFile(filepath.Join(dir, "dev.pub"))
	cfg := config.Default()
	cfg.Name, cfg.AdminKey, cfg.KeyPepper, cfg.DataDir = "cli-hub", "admin-0123456789abcdef0123456789abcdef", "pep", dir
	cfg.PublisherKeys = append(cfg.PublisherKeys, devPub)
	st, err := store.Open(filepath.Join(dir, "hub.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(cfg, st, server.Build{Version: "t", Commit: "t"})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() { srv.Drain(); ts.Close(); st.Close() })
	t.Setenv("AIGW_ADMIN_KEY", cfg.AdminKey)
	t.Setenv("AIGW_HUB", ts.URL)

	rel := filepath.Join(dir, "rel")
	os.MkdirAll(rel, 0o755)
	files := map[string]string{"kinherd-node-linux-amd64": "bin", "install.sh": "#!/bin/sh\n"}
	sums := ""
	for _, n := range []string{"kinherd-node-linux-amd64", "install.sh"} {
		os.WriteFile(filepath.Join(rel, n), []byte(files[n]), 0o644)
		s, _ := fileSHA256(filepath.Join(rel, n))
		sums += s + "  " + n + "\n"
	}
	os.WriteFile(filepath.Join(rel, "SHA256SUMS"), []byte(sums), 0o644)
	mf := filepath.Join(rel, "release.json")
	if _, err := aigw(t, "release", "manifest", "-release", "node-v0.4.0", rel); err != nil {
		t.Fatal(err)
	}
	if out, err := aigw(t, "release", "sign-sums", "-key", filepath.Join(dir, "dev.key"), rel); err != nil || !strings.Contains(out, "now unsigned") {
		t.Fatalf("sign-sums: %v %s", err, out)
	}
	if out, err := aigw(t, "release", "sign-sums", "-append", "-key", filepath.Join(dir, "prod.key"), rel); err != nil {
		t.Fatalf("sign-sums prod: %v %s", err, out)
	}
	for _, c := range []struct {
		keys []string
		ok   bool
	}{{[]string{"dev"}, true}, {[]string{"prod"}, true}, {[]string{"dev", "prod"}, true}, {[]string{"other"}, false}} {
		args := []string{"release", "verify-sums"}
		for _, k := range c.keys {
			args = append(args, "-pub", filepath.Join(dir, k+".pub"))
		}
		out, err := aigw(t, append(args, rel)...)
		if c.ok != (err == nil) {
			t.Errorf("verify-sums trusting %v: %v %s", c.keys, err, out)
		}
	}
	if _, err := aigw(t, "release", "verify-sums", "-dev", "-pub", filepath.Join(dir, "dev.pub"), "-release", "node-v0.3.0", rel); err == nil {
		t.Error("verify-sums accepted another release's name")
	}
	if _, err := aigw(t, "release", "push", rel); err == nil {
		t.Fatal("pushed with release.json unsigned after sign-sums")
	}
	if _, err := aigw(t, "sign", "-key", filepath.Join(dir, "dev.key"), mf); err != nil {
		t.Fatal(err)
	}
	if out, err := aigw(t, "release", "push", rel); err != nil || !strings.Contains(out, "stored    node-v0.4.0") {
		t.Fatalf("push: %v %s", err, out)
	}
	res, err := http.Get(ts.URL + "/downloads/node-v0.4.0/SHA256SUMS.sig")
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("SHA256SUMS.sig: %v %v", err, res)
	}
	res.Body.Close()
	// a file changed after signing: verify-sums catches it
	os.WriteFile(filepath.Join(rel, "install.sh"), []byte("evil"), 0o644)
	if _, err := aigw(t, "release", "verify-sums", "-pub", filepath.Join(dir, "dev.pub"), rel); err == nil {
		t.Fatal("verify-sums passed a tampered file")
	}
}
