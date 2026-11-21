// SPDX-License-Identifier: Apache-2.0

package store

import (
	"path/filepath"
	"testing"
	"time"
)

// A database written before usage carried an owner gets owner_id from the keys on open, once.
func TestOwnerBackfillMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	s, err := Open(path, "")
	if err != nil {
		t.Fatal(err)
	}
	bob, err := s.CreateOwner("bob")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CreateKey("pep", NewKey{Name: "bob.app", Owner: bob.ID}); err != nil {
		t.Fatal(err)
	}
	old, _, err := s.CreateKey("pep", NewKey{Name: "mac"}) // the operator's, revoked later: its history keeps its owner
	if err != nil {
		t.Fatal(err)
	}
	_ = s.RevokeKey(old.ID)
	db := s.DB()
	// A name two owners used one after the other: its old rows cannot be attributed and stay owner 0.
	carol, _ := s.CreateOwner("carol")
	shared, _, _ := s.CreateKey("pep", NewKey{Name: "shared", Owner: bob.ID})
	_ = s.RevokeKey(shared.ID)
	if _, _, err := s.CreateKey("pep", NewKey{Name: "shared", Owner: carol.ID}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{ // the tables as they were before usage carried an owner
		`DROP TABLE usage_daily`,
		`CREATE TABLE usage_daily (day TEXT NOT NULL, key_name TEXT NOT NULL, model TEXT NOT NULL, requests INTEGER NOT NULL,
			errors INTEGER NOT NULL, bytes_in INTEGER NOT NULL, ms_total INTEGER NOT NULL, tickets INTEGER NOT NULL DEFAULT 0,
			direct INTEGER NOT NULL DEFAULT 0, direct_errors INTEGER NOT NULL DEFAULT 0, direct_bytes_in INTEGER NOT NULL DEFAULT 0,
			direct_ms_total INTEGER NOT NULL DEFAULT 0, routes INTEGER NOT NULL DEFAULT 0, PRIMARY KEY (day, key_name, model))`,
		`ALTER TABLE audit DROP COLUMN owner_id`,
		`DELETE FROM meta WHERE k='migrate.owners'`,
		`INSERT INTO usage_daily(day,key_name,model,requests,errors,bytes_in,ms_total) VALUES
			('2026-11-01','bob.app','m',5,1,500,50), ('2026-11-01','mac','m',2,0,20,4), ('2026-11-01','admin','',3,0,0,3),
			('2026-11-01','gone','m',1,0,1,1), ('2026-11-01','shared','m',4,0,4,4), ('2026-11-02','bob.app','m',7,0,700,70)`,
		`INSERT INTO audit(ts,key_name,ip,method,endpoint,status,ms,bytes_in,bytes_out) VALUES
			(1,'bob.app','10.0.0.1','POST','/v1/x',200,1,1,1), (2,NULL,'10.0.0.2','GET','/v1/x',401,1,0,0), (3,'mac','10.0.0.3','POST','/v1/x',200,1,1,1)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	s.Close()
	if s, err = Open(path, ""); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	u, err := s.UsageOf("2026-11-01", AllOwners)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int64{"bob.app": bob.ID, "mac": HomeOwner, "admin": HomeOwner, "gone": 0, "shared": 0}
	for _, x := range u {
		if x.Owner != want[x.Key] {
			t.Errorf("%s %s: owner %d, want %d", x.Day, x.Key, x.Owner, want[x.Key])
		}
	}
	var aud []int64
	rows, _ := s.DB().Query(`SELECT COALESCE(owner_id,0) FROM audit ORDER BY ts`)
	for rows.Next() {
		var o int64
		_ = rows.Scan(&o)
		aud = append(aud, o)
	}
	rows.Close()
	if len(aud) != 3 || aud[0] != bob.ID || aud[1] != 0 || aud[2] != HomeOwner {
		t.Fatalf("audit owners %v", aud)
	}
	// by owner: bob's two days, the operator's one; the row without a known key is left out.
	ou, err := s.OwnerUsageSince("2026-11-01", "", AllOwners)
	if err != nil || len(ou) != 3 {
		t.Fatalf("owner usage %+v %v", ou, err)
	}
	if ou[0].Day != "2026-11-02" || ou[0].Owner != bob.ID || ou[0].Requests != 7 || ou[0].BytesIn != 700 {
		t.Fatalf("newest first: %+v", ou[0])
	}
	if ou[1].Owner != HomeOwner || ou[1].Requests != 5 || ou[2].Owner != bob.ID || ou[2].Requests != 5 || ou[2].Errors != 1 {
		t.Fatalf("2026-11-01: %+v", ou[1:])
	}
	// An owner-0 row is never adopted: carol's new use of "shared" that day is a row of its own.
	s.Record(Entry{Time: time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC), Key: "shared", Owner: carol.ID, IP: "x", Method: "POST", Endpoint: "/v1/x", Model: "m", Status: 200})
	s.Flush()
	if cu, _ := s.OwnerUsageSince("2026-11-01", "2026-11-01", carol.ID); len(cu) != 1 || cu[0].Requests != 1 {
		t.Fatalf("carol adopted the old rows: %+v", cu)
	}
	var orphan int64
	_ = s.DB().QueryRow(`SELECT requests FROM usage_daily WHERE key_name='shared' AND owner_id=0`).Scan(&orphan)
	if orphan != 4 {
		t.Fatalf("owner-0 row changed: %d", orphan)
	}
	// The flag keeps the backfill from running again: a row inserted with owner 0 later stays 0.
	if _, err := s.DB().Exec(`INSERT INTO usage_daily(day,key_name,model,requests,errors,bytes_in,ms_total) VALUES('2026-11-03','bob.app','m',1,0,0,0)`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if s, err = Open(path, ""); err != nil {
		t.Fatal(err)
	}
	if ou, _ := s.OwnerUsageSince("2026-11-03", "", bob.ID); len(ou) != 0 {
		t.Fatalf("backfill ran twice: %+v", ou)
	}
}

// New rows carry the owner (given, or looked up from the key) and the response bytes, relayed and direct.
func TestOwnerUsageTotals(t *testing.T) {
	s := open(t)
	bob, _ := s.CreateOwner("bob")
	_, _, _ = s.CreateKey("pep", NewKey{Name: "bob.a", Owner: bob.ID})
	_, _, _ = s.CreateKey("pep", NewKey{Name: "bob.b", Owner: bob.ID})
	_, _, _ = s.CreateKey("pep", NewKey{Name: "home"})
	now := time.Now()
	s.Record(Entry{Time: now, Key: "bob.a", Owner: bob.ID, IP: "x", Method: "POST", Endpoint: "/v1/models/m/run", Model: "m", Status: 200, BytesIn: 100, BytesOut: 1000})
	s.Record(Entry{Time: now, Key: "bob.b", Owner: bob.ID, IP: "x", Method: "POST", Endpoint: "/v1/models/n/run", Model: "n", Status: 500, BytesIn: 10, BytesOut: 20})
	s.Record(Entry{Time: now, Key: "bob.a", Owner: bob.ID, IP: "direct", Method: "POST", Endpoint: "/v1/models/m/run", Model: "m", Status: 200,
		BytesIn: 7, BytesOut: 70, Source: SourceDirect})
	s.Record(Entry{Time: now, Key: "home", Owner: HomeOwner, IP: "x", Method: "POST", Endpoint: "/v1/route", Model: "m", Status: 200, BytesIn: 5, BytesOut: 50,
		Source: SourceTicket, Tickets: 2})
	s.Record(Entry{Time: now, IP: "x", Method: "GET", Endpoint: "/v1/models", Status: 401}) // no key: no usage
	// An entry without an owner is never attributed by its key's name.
	s.Record(Entry{Time: now, Key: "bob.a", IP: "x", Method: "POST", Endpoint: "/v1/models/m/run", Model: "m", Status: 200, BytesIn: 1})
	s.Flush()
	ou, err := s.OwnerUsageSince(Day(now), "", AllOwners)
	if err != nil || len(ou) != 2 {
		t.Fatalf("%+v %v", ou, err)
	}
	var b, h OwnerUsage
	for _, x := range ou {
		if x.Owner == bob.ID {
			b = x
		} else {
			h = x
		}
	}
	if b.Requests != 3 || b.Errors != 1 || b.Direct != 1 || b.Relayed() != 2 || b.BytesIn != 110 || b.BytesOut != 1020 ||
		b.DirectBytesIn != 7 || b.DirectBytesOut != 70 {
		t.Fatalf("bob %+v", b)
	}
	if h.Owner != HomeOwner || h.Routes != 1 || h.Tickets != 2 || h.Relayed() != 0 || h.BytesOut != 50 {
		t.Fatalf("home %+v", h)
	}
	u, _ := s.UsageOf(Day(now), bob.ID)
	if len(u) != 2 {
		t.Fatalf("bob's rows %+v", u)
	}
	e, _, _ := s.AuditPage(10, 0, "bob.b", "")
	if len(e) != 1 || e[0].Owner != bob.ID {
		t.Fatalf("audit owner %+v", e)
	}
}

// Two owners' keys of the same name (one revoked, then the name reused) keep separate usage rows and totals.
func TestOwnerUsageNameReuse(t *testing.T) {
	s := open(t)
	bob, _ := s.CreateOwner("bob")
	carol, _ := s.CreateOwner("carol")
	k, _, _ := s.CreateKey("pep", NewKey{Name: "app", Owner: bob.ID})
	now := time.Now()
	run := func(owner int64, n int) {
		for i := 0; i < n; i++ {
			s.Record(Entry{Time: now, Key: "app", Owner: owner, IP: "x", Method: "POST", Endpoint: "/v1/models/m/run", Model: "m", Status: 200, BytesIn: 10, BytesOut: 100})
		}
	}
	run(bob.ID, 3)
	s.Flush()
	_ = s.RevokeKey(k.ID)
	if _, _, err := s.CreateKey("pep", NewKey{Name: "app", Owner: carol.ID}); err != nil {
		t.Fatal(err)
	}
	run(carol.ID, 2)
	s.Flush()
	ou, _ := s.OwnerUsageSince(Day(now), "", AllOwners)
	got := map[int64]OwnerUsage{}
	for _, u := range ou {
		got[u.Owner] = u
	}
	if len(ou) != 2 || got[bob.ID].Requests != 3 || got[carol.ID].Requests != 2 || got[carol.ID].BytesOut != 200 {
		t.Fatalf("totals merged: %+v", ou)
	}
	if n, _ := s.OwnerRequestsOnDay(carol.ID, Day(now)); n != 2 {
		t.Fatalf("carol's account quota counts bob's requests: %d", n)
	}
}
