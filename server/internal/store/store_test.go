// SPDX-License-Identifier: Apache-2.0

package store

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"kinherd.dev/hub/server/seed"
)

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "hub.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestKeysLifecycle(t *testing.T) {
	s := open(t)
	k, secret, err := s.CreateKey("pep", NewKey{Name: "mac", Scopes: []string{"clip-*"}, RatePerMin: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(secret) != len(SecretPrefix)+43 || k.Kind != KindClient || k.Prefix != secret[:12] {
		t.Fatalf("bad key %+v %q", k, secret)
	}
	if _, _, err := s.CreateKey("pep", NewKey{Name: "mac"}); err != ErrNameTaken {
		t.Fatalf("want ErrNameTaken, got %v", err)
	}
	got, err := s.KeyByHash(Hash("pep", secret))
	if err != nil || got.ID != k.ID || got.Scopes[0] != "clip-*" {
		t.Fatalf("lookup: %v %+v", err, got)
	}
	if _, err := s.KeyByHash(Hash("other-pepper", secret)); err == nil {
		t.Fatal("a different pepper must not match")
	}
	if err := s.RevokeKey(k.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.KeyByHash(Hash("pep", secret)); err == nil {
		t.Fatal("revoked key still authenticates")
	}
	if err := s.RevokeKey(k.ID); err == nil {
		t.Fatal("double revoke should fail")
	}
	// the name is free again
	if _, _, err := s.CreateKey("pep", NewKey{Name: "mac", Kind: KindNode}); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []NewKey{{Name: ""}, {Name: "a b"}, {Name: "x", Kind: "admin"}, {Name: "x", Scopes: []string{"a b"}}, {Name: "x", RatePerMin: -1}} {
		if _, _, err := s.CreateKey("pep", bad); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
}

func TestAuditAndUsage(t *testing.T) {
	s := open(t)
	_, _, _ = s.CreateKey("p", NewKey{Name: "mac"})
	now := time.Now().UTC()
	for i := 0; i < 3; i++ {
		s.Record(Entry{Time: now, Key: "mac", IP: "1.2.3.4", Method: "POST", Endpoint: "/v1/models/m/run", Model: "m", Node: "tv", Status: 200, MS: 10, BytesIn: 100})
	}
	s.Record(Entry{Time: now, Key: "mac", IP: "1.2.3.4", Method: "POST", Endpoint: "/v1/models/m/run", Model: "m", Status: 503, MS: 1})
	s.Record(Entry{Time: now, IP: "1.2.3.4", Method: "GET", Endpoint: "/v1/models", Status: 401})
	s.Flush()
	entries, total, err := s.AuditPage(2, 0, "", "")
	if err != nil || total != 5 || len(entries) != 2 || entries[0].Status != 401 {
		t.Fatalf("audit: %v total=%d %+v", err, total, entries)
	}
	u, err := s.UsageSince(Day(now))
	if err != nil || len(u) != 1 || u[0].Requests != 4 || u[0].Errors != 1 || u[0].AvgMS != 7 {
		t.Fatalf("usage: %v %+v", err, u)
	}
	n, _ := s.RequestsOnDay("mac", Day(now))
	if n != 4 {
		t.Fatalf("quota count %d", n)
	}
	keys, _ := s.ListKeys(false)
	if keys[0].LastUsedAt == nil {
		t.Fatal("last used not updated")
	}
	req, errs, _ := s.Counts(now.Add(-time.Minute))
	if req != 5 || errs != 2 {
		t.Fatalf("counts %d %d", req, errs)
	}
}

func TestRegistrySeedIngestFilter(t *testing.T) {
	s := open(t)
	applied, err := s.Seed(seed.Registry)
	if err != nil || !applied {
		t.Fatalf("seed: %v %v", applied, err)
	}
	if again, _ := s.Seed(seed.Registry); again {
		t.Fatal("same seed version applied twice")
	}
	all, _ := s.Results(Filter{})
	if len(all) != 11 {
		t.Fatalf("want 11 seeded results, got %d", len(all))
	}
	tv, _ := s.Results(Filter{Device: "tcl", Status: "fails"})
	if len(tv) != 3 {
		t.Fatalf("want 3 TV failures, got %d", len(tv))
	}
	lite4, _ := s.Results(Filter{Model: "efficientnet-lite4-int8"})
	if len(lite4) != 1 || lite4[0].Status != "tweaks" || *lite4[0].P50MS != 22 || lite4[0].Tweaks == "" {
		t.Fatalf("lite4 %+v", lite4)
	}
	glob, _ := s.Results(Filter{Model: "efficientnet-*"})
	if len(glob) != 3 {
		t.Fatalf("glob %d", len(glob))
	}
	// automatic benchmark ingest replaces the node's previous auto result
	dev := Device{Manufacturer: "Acme", Model: "Box", SoC: "X1", OS: "Android 15", RAMMB: 4096, Accelerators: []string{"npu"}}
	p := 3.5
	for i := 0; i < 3; i++ {
		if _, err := s.AddResult(Result{Model: "stub", Version: "1", Device: dev, Backend: "cpu", Status: "works", P50MS: &p, Source: "auto", SubmittedBy: "box"}); err != nil {
			t.Fatal(err)
		}
	}
	auto, _ := s.Results(Filter{Model: "stub"})
	if len(auto) != 1 || auto[0].Device.Name != "Acme Box" {
		t.Fatalf("auto ingest %+v", auto)
	}
	if _, err := s.AddResult(Result{Model: "stub", Device: dev, Status: "maybe", Source: "manual"}); err == nil {
		t.Fatal("bad status accepted")
	}
	if _, err := s.AddResult(Result{Model: "stub", Device: Device{Model: "x"}, Status: "works", Source: "manual"}); err == nil {
		t.Fatal("device without manufacturer accepted")
	}
	devs, _ := s.Devices()
	if len(devs) != 3 {
		t.Fatalf("devices %d", len(devs))
	}
}

// A database created before direct connections gains the new columns on open.
func TestMigrateAddsColumns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	s, err := Open(path, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(`ALTER TABLE usage_daily DROP COLUMN direct`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if s, err = Open(path, ""); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.Record(Entry{Time: time.Now(), Key: "k", IP: "direct", Method: "POST", Endpoint: "/v1/models/m/run", Model: "m", Status: 200, MS: 3, Source: SourceDirect})
	s.Flush()
	u, err := s.UsageSince(Day(time.Now()))
	if err != nil || len(u) != 1 || u[0].Direct != 1 || u[0].Requests != 1 {
		t.Fatalf("usage after migration %+v %v", u, err)
	}
}

// A database from before keys had owners opens, and gains the owner and direct-use indexes after the columns.
func TestMigrateIndexesOnOldKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE keys (id INTEGER PRIMARY KEY, name TEXT NOT NULL, kind TEXT NOT NULL CHECK (kind IN ('client','node')),
		prefix TEXT NOT NULL, hash TEXT NOT NULL UNIQUE, scopes TEXT NOT NULL, rate_per_min INTEGER NOT NULL DEFAULT 0,
		daily_quota INTEGER NOT NULL DEFAULT 0, enabled INTEGER NOT NULL DEFAULT 1, created_at INTEGER NOT NULL, last_used_at INTEGER, revoked_at INTEGER);
		INSERT INTO keys(name,kind,prefix,hash,scopes,created_at) VALUES('old','client','p','h','*',1)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	s, err := Open(path, "")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, ix := range []string{"keys_owner", "direct_uses_at"} {
		var n int
		if err := s.DB().QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?`, ix).Scan(&n); err != nil || n != 1 {
			t.Fatalf("index %s: %d %v", ix, n, err)
		}
	}
	if n, err := s.ActiveKeyCount(HomeOwner, KindClient); err != nil || n != 1 {
		t.Fatalf("old key after migration: %d %v", n, err)
	}
}
