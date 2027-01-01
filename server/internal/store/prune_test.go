// SPDX-License-Identifier: Apache-2.0

package store

import (
	"database/sql/driver"
	"fmt"
	"testing"
	"time"

	"modernc.org/sqlite"
)

// Every retention deletes what is older than its limit, also more than one step of it, and nothing else.
func TestPruneInSteps(t *testing.T) {
	s := open(t)
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	const old = 2*pruneStep + 7
	for _, c := range []struct {
		table, insert string // one old row per n, and three that stay
		at, keep      any
		prune         func() (int64, error)
	}{
		{"audit", `INSERT INTO audit(ts,ip,method,endpoint,status,ms,bytes_in,bytes_out) SELECT ?1,'','','',200,0,0,0 FROM n`,
			time.Now().AddDate(0, 0, -15).UnixMilli(), time.Now().AddDate(0, 0, -13).UnixMilli(), func() (int64, error) { return s.PruneAudit(14) }},
		{"usage_daily", `INSERT INTO usage_daily(day,key_name,model,requests,errors,bytes_in,ms_total) SELECT ?1,i,'m',1,0,0,0 FROM n`,
			"2026-10-31", "2026-11-01", func() (int64, error) { return s.PruneUsage(30, now) }},
		{"account_events", `INSERT INTO account_events(ts,actor,event) SELECT ?1,'system','x' FROM n`,
			now.AddDate(0, 0, -31).UnixMilli(), now.AddDate(0, 0, -29).UnixMilli(), func() (int64, error) { return s.PruneAccountEvents(30, now) }},
		{"events", `INSERT INTO events(created_at,id,type,owner_id,body) SELECT ?1,?1||'-'||i,'x',0,'' FROM n`,
			now.AddDate(0, 0, -31).UnixMilli(), now.AddDate(0, 0, -29).UnixMilli(), func() (int64, error) { return s.PruneEvents(30, now) }},
		{"direct_tickets", `INSERT INTO direct_tickets(issued_at,jti,key_id,key_name,node,model,expires_at) SELECT ?1,?1||'-'||i,1,'','','',0 FROM n`,
			now.Unix() - 1, now.Unix(), func() (int64, error) { return s.PruneTickets(now) }},
		{"direct_uses", `INSERT INTO direct_uses(at,jti,seq) SELECT ?1,?1,i FROM n`,
			now.UnixMilli() - 1, now.UnixMilli(), func() (int64, error) { _, err := s.PruneTickets(now); return old, err }},
	} {
		for n, at := range map[int]any{old: c.at, 3: c.keep} {
			if _, err := s.DB().Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?2) `+c.insert, at, n); err != nil {
				t.Fatal(c.table, err)
			}
		}
		n, err := c.prune()
		var left int
		if err := s.DB().QueryRow(`SELECT COUNT(*) FROM ` + c.table).Scan(&left); err != nil {
			t.Fatal(err)
		}
		if err != nil || n != old || left != 3 {
			t.Errorf("%s: %d deleted, %d left, %v; want %d and 3", c.table, n, left, err, old)
		}
	}
}

func init() {
	sqlite.MustRegisterScalarFunction("sleep_ms", 1, func(_ *sqlite.FunctionContext, a []driver.Value) (driver.Value, error) {
		time.Sleep(time.Duration(a[0].(int64)) * time.Millisecond)
		return nil, nil
	})
}

// A prune leaves the write lock to others after each step, also where a step takes long.
func TestPruneLetsOthersWrite(t *testing.T) {
	s := open(t)
	const steps = 10
	if _, err := s.DB().Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?)
		INSERT INTO audit(ts,ip,method,endpoint,status,ms,bytes_in,bytes_out) SELECT i,'','','',200,0,0,0 FROM n`, steps*pruneStep); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(fmt.Sprintf(`CREATE TABLE seen(left_over INTEGER);
		CREATE TRIGGER slow_step AFTER DELETE ON audit WHEN old.id%%%d=0 BEGIN SELECT sleep_ms(90); END`, pruneStep)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := s.PruneAudit(1); done <- err }()
	for running := true; running; {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			running = false
		default:
			if _, err := s.DB().Exec(`INSERT INTO seen SELECT COUNT(*) FROM audit`); err != nil {
				t.Fatal(err)
			}
		}
	}
	var pauses int
	if err := s.DB().QueryRow(`SELECT COUNT(DISTINCT left_over) FROM seen WHERE left_over BETWEEN 1 AND ?`, steps*pruneStep-1).Scan(&pauses); err != nil {
		t.Fatal(err)
	}
	if pauses < steps/2 {
		t.Errorf("another writer got in after %d of %d steps", pauses, steps)
	}
}
