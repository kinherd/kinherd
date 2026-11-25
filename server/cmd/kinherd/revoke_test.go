// SPDX-License-Identifier: Apache-2.0

package main

import (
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

// Throwaway keys made in a temp dir: "pub" is what the hub trusts, "other" is not.
func TestRevokeNewSignVerifyPush(t *testing.T) {
	dir := t.TempDir()
	_, _ = aigw(t, "keygen", "-out", dir, "-name", "pub")
	_, _ = aigw(t, "keygen", "-out", dir, "-name", "other")
	key, pub, otherKey := filepath.Join(dir, "pub.key"), filepath.Join(dir, "pub.pub"), filepath.Join(dir, "other.key")
	pk, _ := signing.ReadPublicFile(pub)

	l1, l2, bad := filepath.Join(dir, "r1.json"), filepath.Join(dir, "r2.json"), filepath.Join(dir, "bad.json")
	if out, err := aigw(t, "revoke", "new", "-serial", "1", "-package", "clip-l14-336@1", "-recipe", "pixel@2", "-o", l1); err != nil || !strings.Contains(out, "unsigned") {
		t.Fatalf("new: %v %s", err, out)
	}
	if out, err := aigw(t, "revoke", "verify", "-pub", pub, l1); err == nil || !strings.Contains(out, "not signed") {
		t.Fatalf("unsigned verified: %v %s", err, out)
	}
	if out, err := aigw(t, "revoke", "sign", "-key", key, l1); err != nil || !strings.Contains(out, "signed") {
		t.Fatalf("sign: %v %s", err, out)
	}
	if out, err := aigw(t, "revoke", "verify", "-pub", pub, l1); err != nil || !strings.Contains(out, "1 package(s), 1 recipe(s)") {
		t.Fatalf("verify: %v %s", err, out)
	}
	if out, err := aigw(t, "revoke", "new", "-serial", "2", "-from", l1, "-package", "efficientnet-lite4-int8@*", "-key", key, "-o", l2); err != nil || !strings.Contains(out, "2 package(s)") {
		t.Fatalf("new -from: %v %s", err, out)
	}
	_, _ = aigw(t, "revoke", "new", "-serial", "3", "-key", otherKey, "-o", bad)
	if out, err := aigw(t, "revoke", "new", "-serial", "1", "-package", "../x@1"); err == nil {
		t.Fatalf("bad id accepted: %s", out)
	}

	cfg := config.Default()
	cfg.Name, cfg.AdminKey, cfg.KeyPepper, cfg.DataDir = "cli-hub", "admin-0123456789abcdef0123456789abcdef", "pep", dir
	cfg.PublisherKeys = append(cfg.PublisherKeys, pk)
	st, err := store.Open(filepath.Join(dir, "hub.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(cfg, st, server.Build{Version: "t", Commit: "t"})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() { srv.Drain(); ts.Close(); st.Close() })
	t.Setenv("AIGW_ADMIN_KEY", cfg.AdminKey)
	t.Setenv("AIGW_HUB", ts.URL)
	if out, err := aigw(t, "revoke", "list"); err != nil || !strings.Contains(out, "no revocation list") {
		t.Fatalf("list empty: %v %s", err, out)
	}
	if out, err := aigw(t, "revoke", "push", bad); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("untrusted signer: %v %s", err, out)
	}
	if out, err := aigw(t, "revoke", "push", l2); err != nil || !strings.Contains(out, "revocation list 2") {
		t.Fatalf("push: %v %s", err, out)
	}
	if out, err := aigw(t, "revoke", "push", l1); err == nil || !strings.Contains(err.Error(), "409") {
		t.Fatalf("lower serial: %v %s", err, out)
	}
	out, err := aigw(t, "revoke", "list")
	if err != nil || !strings.Contains(out, "current   serial 2") || !strings.Contains(out, "package efficientnet-lite4-int8@*") || !strings.Contains(out, "recipe  pixel@2") {
		t.Fatalf("list: %v %s", err, out)
	}
	if b, _ := os.ReadFile(l2); !strings.Contains(string(b), `"signature"`) {
		t.Fatal("not signed")
	}
}
