// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/server"
	"kinherd.dev/hub/server/internal/store"
)

func cliHub(t *testing.T, name string) (*httptest.Server, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Name, cfg.AdminKey, cfg.KeyPepper, cfg.DataDir, cfg.PublicBase = name, "admin-0123456789abcdef0123456789abcdef", "pep", dir, "https://"+name+".test"
	st, err := store.Open(filepath.Join(dir, "hub.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(cfg, st, server.Build{Version: "t", Commit: "t"})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() { srv.Drain(); ts.Close(); st.Close() })
	t.Setenv("AIGW_ADMIN_KEY", cfg.AdminKey)
	return ts, st
}

func TestExportImportCommands(t *testing.T) {
	a, sa := cliHub(t, "hub-a")
	u, _, err := sa.CreateAccount(store.NewAccount{Handle: "alice", WebAuthnID: []byte("wid"), Passkey: store.Passkey{CredentialID: []byte("c"), Data: []byte("{}")},
		Limits: store.Limits{MaxKeys: 3, MaxNodes: 3}})
	if err != nil {
		t.Fatal(err)
	}
	_, secret, err := sa.CreateKey("pep", store.NewKey{Name: "alice.laptop", Owner: u.Owner})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := cliHub(t, "hub-b")
	file := filepath.Join(t.TempDir(), "alice.json")
	t.Setenv("AIGW_HUB", a.URL)
	if _, err := aigw(t, "export"); err == nil {
		t.Fatal("export without -owner")
	}
	var out strings.Builder
	if err := run([]string{"export", "-owner", itoa(u.Owner)}, &out, &out); err != nil {
		t.Fatalf("export: %v %s", err, out.String())
	}
	if !strings.Contains(out.String(), `"format": "aigw-export-v1"`) || strings.Contains(out.String(), secret) {
		t.Fatalf("export output: %s", out.String())
	}
	_ = os.WriteFile(file, []byte(out.String()), 0o600)
	t.Setenv("AIGW_HUB", b.URL)
	got, err := aigw(t, "import", file)
	if err != nil || !strings.Contains(got, "account   alice") || !strings.Contains(got, "https://hub-b.test/account/enrol?code=") ||
		!strings.Contains(got, "alice.laptop") || strings.Contains(got, secret) {
		t.Fatalf("import: %v %s", err, got)
	}
	if got, err := aigw(t, "import", file); err == nil || !strings.Contains(got+err.Error(), "409") {
		t.Fatalf("second import: %v %s", err, got)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
