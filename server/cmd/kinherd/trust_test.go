// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/server"
	"kinherd.dev/hub/server/internal/signing"
	"kinherd.dev/hub/server/internal/store"
)

// Throwaway keys made in a temp dir: "old" is what the nodes and the hub trust, "prod" replaces it.
func TestTrustNewSignVerifyPush(t *testing.T) {
	dir := t.TempDir()
	_, _ = aigw(t, "keygen", "-out", dir, "-name", "old")
	_, _ = aigw(t, "keygen", "-out", dir, "-name", "prod")
	oldKey, oldPub, prodKey, prodPub := filepath.Join(dir, "old.key"), filepath.Join(dir, "old.pub"), filepath.Join(dir, "prod.key"), filepath.Join(dir, "prod.pub")
	op, _ := signing.ReadPublicFile(oldPub)
	pp, _ := signing.ReadPublicFile(prodPub)
	oldID, prodID := signing.KeyID(op), signing.KeyID(pp)

	u1, u2 := filepath.Join(dir, "u1.json"), filepath.Join(dir, "u2.json")
	if out, err := aigw(t, "trust", "new", "-prev", "0", "-add", prodPub+"=production", "-o", u1); err != nil || !strings.Contains(out, "serial 1") {
		t.Fatalf("new: %v %s", err, out)
	}
	if out, err := aigw(t, "trust", "verify", "-pub", oldPub, u1); err == nil || !strings.Contains(out, "not signed") {
		t.Fatalf("unsigned verified: %v %s", err, out)
	}
	if out, err := aigw(t, "trust", "sign", "-key", prodKey, u1); err != nil || !strings.Contains(out, "warning") {
		t.Fatalf("self-sign warning: %v %s", err, out)
	}
	if out, err := aigw(t, "trust", "verify", "-pub", oldPub, u1); err == nil || !strings.Contains(out, "only by a key it adds") {
		t.Fatalf("self-signed verified: %v %s", err, out)
	}
	if out, err := aigw(t, "trust", "sign", "-key", oldKey, u1); err != nil || !strings.Contains(out, "2 signature(s)") {
		t.Fatalf("sign: %v %s", err, out)
	}
	_, _ = aigw(t, "trust", "new", "-prev", "1", "-remove", oldID, "-o", u2)
	_, _ = aigw(t, "trust", "sign", "-key", prodKey, u2)
	out, err := aigw(t, "trust", "verify", "-pub", oldPub, u1, u2)
	if err != nil || !strings.Contains(out, "result    serial 2, trusted "+prodID+",") {
		t.Fatalf("verify chain: %v %s", err, out)
	}
	if out, err := aigw(t, "trust", "verify", "-pub", oldPub, u2); err == nil || !strings.Contains(out, "not signed by a trusted") {
		t.Fatalf("u2 alone: %v %s", err, out)
	}

	cfg := config.Default()
	cfg.Name, cfg.AdminKey, cfg.KeyPepper, cfg.DataDir = "cli-hub", "admin-0123456789abcdef0123456789abcdef", "pep", dir
	cfg.PublisherKeys = append(cfg.PublisherKeys, op)
	st, err := store.Open(filepath.Join(dir, "hub.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(cfg, st, server.Build{Version: "t", Commit: "t"})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() { srv.Drain(); ts.Close(); st.Close() })
	t.Setenv("AIGW_ADMIN_KEY", cfg.AdminKey)
	t.Setenv("AIGW_HUB", ts.URL)
	if out, err := aigw(t, "trust", "push", u2); err == nil || !strings.Contains(err.Error(), "409") {
		t.Fatalf("u2 first: %v %s", err, out)
	}
	if out, err := aigw(t, "trust", "push", u1, u2); err != nil || !strings.Contains(out, "trust update 2 (prev 1)") {
		t.Fatalf("push: %v %s", err, out)
	}
	if out, err := aigw(t, "trust", "list"); err != nil || !strings.Contains(out, "latest trust update serial 2") || !strings.Contains(out, prodID+" (production)") {
		t.Fatalf("list: %v %s", err, out)
	}
}
