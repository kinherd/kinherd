// SPDX-License-Identifier: Apache-2.0

package store

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A request a limit refused is in everything people see and in the audit log, once, and only the number that quotas
// start from leaves it out.
func TestRecordRefused(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(filepath.Join(dir, "hub.db"), filepath.Join(dir, "audit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	o, err := s.CreateOwner("alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CreateKey("pepper", NewKey{Name: "alice.a", Owner: o.ID}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for _, status := range []int{200, 503, 429, 429, 429} {
		e := Entry{Time: now, Key: "alice.a", Owner: o.ID, Method: "POST", Endpoint: "/v1/models/m/run", Status: status}
		if status == 429 {
			s.RecordRefused(e.Key, e.Owner, now)
		} else {
			e.Model = "m"
		}
		s.Record(e)
	}
	s.Flush()
	if n, err := s.RequestsOnDay("alice.a", Day(now)); n != 2 || err != nil {
		t.Errorf("%d requests of the key count for its quota, want 2 (%v)", n, err)
	}
	if n, err := s.OwnerRequestsOnDay(o.ID, Day(now)); n != 2 || err != nil {
		t.Errorf("%d requests of the account count for its quota, want 2 (%v)", n, err)
	}
	if _, n, err := s.AuditPage(100, 0, "", ""); n != 5 || err != nil {
		t.Errorf("%d audit entries, want 5 (%v)", n, err)
	}
	if u, err := s.OwnerUsageSince(Day(now), "", o.ID); err != nil || len(u) != 1 || u[0].Requests != 5 || u[0].Errors != 4 {
		t.Errorf("usage %+v %v", u, err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "audit.jsonl")); err != nil || bytes.Count(b, []byte("\n")) != 5 {
		t.Errorf("audit.jsonl: %v\n%s", err, b)
	}
}

// The first hub's usage table gets the column too, although it is rebuilt on the way, and an older hub goes on writing to
// the table of this one.
func TestRefusedColumnBothWays(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(schema + `INSERT INTO usage_daily VALUES('2026-12-31','a','m',5,3,0,0)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	day := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	for i, want := range []int64{5, 6} { // the second start reads what the first one and the older hub wrote
		s, err := Open(path, "")
		if err != nil {
			t.Fatal(err)
		}
		if n, err := s.RequestsOnDay("a", "2026-12-31"); n != want || err != nil {
			t.Errorf("start %d: %d requests, want %d (%v)", i+1, n, want, err)
		}
		s.RecordRefused("a", 0, day)
		s.Record(Entry{Time: day, Key: "a", Status: 429})
		s.Close()
		old, err := sql.Open("sqlite", "file:"+path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := old.Exec(`INSERT INTO usage_daily(day,key_name,model,requests,errors,bytes_in,ms_total,tickets,routes,owner_id,bytes_out) VALUES('2026-12-31','a','',1,0,0,0,0,0,0,0)
			ON CONFLICT(day,key_name,model,owner_id) DO UPDATE SET requests=requests+excluded.requests`); err != nil {
			t.Fatal(err)
		}
		old.Close()
	}
}
