// SPDX-License-Identifier: Apache-2.0

package store

import (
	"database/sql"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

var checkClause = regexp.MustCompile(`CHECK ?\([^()]*(\([^()]*\))?[^()]*\)`)

// dbShape describes a database's columns, constraints and indexes, without the order columns were added in.
func dbShape(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	m := map[string]string{}
	rows, err := db.Query(`SELECT 'column '||m.name||'.'||p.name, p.type||' notnull='||p."notnull"||' pk='||p.pk||' default='||COALESCE(p.dflt_value,'')
			FROM sqlite_master m, pragma_table_info(m.name) p WHERE m.type='table' AND m.name NOT LIKE 'sqlite_%'
		UNION ALL SELECT 'foreign key '||m.name||'.'||f."from", f."table"||' '||f.on_delete
			FROM sqlite_master m, pragma_foreign_key_list(m.name) f WHERE m.type='table'
		UNION ALL SELECT 'index '||tbl_name||' '||name, COALESCE(sql,'unique') FROM sqlite_master WHERE type='index'
		UNION ALL SELECT 'checks '||name, sql FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(k, "checks ") {
			cs := checkClause.FindAllString(v, -1)
			slices.Sort(cs)
			v = strings.Join(cs, " ")
		}
		m[k] = strings.Join(strings.Fields(strings.ReplaceAll(v, "IF NOT EXISTS ", "")), " ")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return m
}

// A database written by a released hub (testdata/hub-<version>.sql, one dump per release that is kept) opens with
// this code, gets the shape of a new one, and keeps its data: account, key, usage, one settled and one open hold.
func TestUpgradeReleasedDatabases(t *testing.T) {
	want := dbShape(t, open(t).DB())
	dumps, err := filepath.Glob("testdata/hub-*.sql")
	if err != nil || len(dumps) == 0 {
		t.Fatalf("no dumps: %v", err)
	}
	for _, dump := range dumps {
		t.Run(filepath.Base(dump), func(t *testing.T) {
			b, err := os.ReadFile(dump)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "hub.db")
			db, err := sql.Open("sqlite", "file:"+path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(string(b)); err != nil {
				t.Fatal(err)
			}
			db.Close()
			for i := range 2 { // the second open must change nothing
				s, err := Open(path, "")
				if err != nil {
					t.Fatal(err)
				}
				got := dbShape(t, s.DB())
				for _, k := range slices.Sorted(maps.Keys(want)) {
					if g, ok := got[k]; !ok {
						t.Errorf("open %d: missing %s", i+1, k)
					} else if g != want[k] {
						t.Errorf("open %d: %s\n upgraded %s\n new      %s", i+1, k, g, want[k])
					}
				}
				for k, g := range got {
					if _, ok := want[k]; !ok {
						t.Errorf("open %d: not in a new database: %s %s", i+1, k, g)
					}
				}
				if err := s.CreditCheck(); err != nil {
					t.Error(err)
				}
				s.Close()
			}
			s, err := Open(path, "")
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			alice, err := s.Owner(2)
			if err != nil || alice.Name != "alice" || alice.Keys != 1 || alice.Balance != 80*c1 || alice.Held != 10*c1 {
				t.Errorf("owner %+v %v", alice, err)
			}
			if u, err := s.UsageOf("2000-01-01", AllOwners); err != nil || len(u) != 1 || u[0].Key != "alice.k" || u[0].Requests != 1 {
				t.Errorf("usage %+v %v", u, err)
			}
			if h, err := s.Refund("h2", ""); err != nil || h.State != HoldRefunded {
				t.Errorf("open hold %+v %v", h, err)
			}
			if b, err := s.Balance(2); err != nil || b != 90*c1 {
				t.Errorf("balance after the refund %s %v", b, err)
			}
			if err := s.CreditCheck(); err != nil {
				t.Error(err)
			}
			var broken int
			if err := s.DB().QueryRow(`SELECT COUNT(*) FROM pragma_foreign_key_check`).Scan(&broken); err != nil || broken != 0 {
				t.Errorf("%d broken foreign keys %v", broken, err)
			}
		})
	}
}
