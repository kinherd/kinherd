// SPDX-License-Identifier: Apache-2.0

package store

import (
	"database/sql/driver"
	"fmt"
	"strings"
	"testing"
	"time"

	"modernc.org/sqlite"
)

// Every retention deletes what is older than its limit, also more than one step of it, and nothing else.
func TestPruneInSteps(t *testing.T) {
	s := open(t)
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	const old = 2*pruneStep + 7
	newAccount(t, s, "alice", "") // the rows of sign-ins belong to user 1
	if _, err := s.DB().Exec(`DELETE FROM recovery_codes`); err != nil {
		t.Fatal(err)
	}
	const idle = 12 * time.Hour
	gone := now.AddDate(0, 0, -30).UnixMilli()
	signins := func() (int64, error) { return s.PruneSignins(30, idle, now) }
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
		{"account_sessions", `INSERT INTO account_sessions(last_seen,hash,user_id,csrf,created_at,expires_at) SELECT ?1,?1||'-'||i,1,'',0,0 FROM n`,
			gone - idle.Milliseconds() - 1, gone - idle.Milliseconds(), signins},
		{"pairings", `INSERT INTO pairings(expires_at,code_hash,created_at) SELECT ?1,?1||'-'||i,0 FROM n`, gone - 1, gone, signins},
		{"device_auth", `INSERT INTO device_auth(expires_at,device_hash,user_hash,created_at,interval_sec,status) SELECT ?1,?1||'-'||i,?1||'-'||i,0,5,'consumed' FROM n`,
			gone - 1, gone, signins},
		{"account_enrolments", `INSERT INTO account_enrolments(expires_at,user_id,hash,created_at) SELECT ?1,1,?1||'-'||i,0 FROM n`, gone - 1, gone, signins},
		{"recovery_codes", `INSERT INTO recovery_codes(used_at,user_id,hash) SELECT ?1,1,?1||'-'||i FROM n`, gone - 1, gone, signins},
	} {
		for _, r := range []struct {
			at any
			n  int
		}{{c.at, old}, {c.keep, 3}} {
			if _, err := s.DB().Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?2) `+c.insert, r.at, r.n); err != nil {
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

// The clean-up of sign-ins leaves invites, whatever became of them, and everything that still works.
func TestPruneSigninsKeeps(t *testing.T) {
	s := open(t)
	u, _ := newAccount(t, s, "alice", "")
	tok, _, err := s.CreateSession(u.ID, "192.0.2.1", "browser", 30*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CreatePairing("pepper", "tv", 15*time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.CreateDeviceAuth("pepper", "tv", "", "192.0.2.1", 15*time.Minute, 5); err != nil {
		t.Fatal(err)
	}
	code, _, err := s.NewEnrolment(u.ID, 72*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for _, how := range []string{"expires_at=0", "uses_left=0", "revoked_at=1, expires_at=0"} { // expired, used up, revoked
		inv, _, err := s.CreateInvite(how, time.Hour, 1)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB().Exec(`UPDATE invites SET created_at=0, `+how+` WHERE id=?`, inv.ID); err != nil {
			t.Fatal(err)
		}
	}
	rows := func(now time.Time) (sum int) {
		t.Helper()
		if _, err := s.PruneSignins(30, 12*time.Hour, now); err != nil {
			t.Fatal(err)
		}
		for _, table := range []string{"account_sessions", "pairings", "device_auth", "account_enrolments"} {
			var n int
			if err := s.DB().QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
				t.Fatal(err)
			}
			sum += n
		}
		return sum
	}
	if n := rows(time.Now()); n != 4 {
		t.Errorf("%d of 4 fresh rows left", n)
	}
	if _, _, ok := s.Session(tok, 12*time.Hour); !ok {
		t.Error("the session ended")
	}
	if _, err := s.EnrolmentUser(code); err != nil {
		t.Errorf("the enrolment code: %v", err)
	}
	if n := rows(time.Now().AddDate(0, 0, 29)); n != 4 {
		t.Errorf("after 29 days %d of 4 rows left", n)
	}
	if n := rows(time.Now().AddDate(3, 0, 0)); n != 2 {
		t.Errorf("after three years %d rows left, want the newest pairing code and device request", n)
	}
	if inv, err := s.Invites(); err != nil || len(inv) != 3 {
		t.Errorf("%d of 3 invites left, %v", len(inv), err)
	}
	if n, err := s.RecoveryCodesLeft(u.ID); err != nil || n == 0 {
		t.Errorf("%d unused recovery codes left, %v", n, err)
	}
}

// One table that cannot be cleaned up does not keep the others from it.
func TestPruneSigninsGoesOn(t *testing.T) {
	s := open(t)
	if _, err := s.DB().Exec(`INSERT INTO device_auth(expires_at,device_hash,user_hash,created_at,interval_sec,status) VALUES(1,'a','a',0,5,'pending'),(1,'b','b',0,5,'pending');
		DROP TABLE pairings`); err != nil {
		t.Fatal(err)
	}
	if n, err := s.PruneSignins(30, time.Hour, time.Now()); n != 1 || err == nil || !strings.Contains(err.Error(), "pairings") {
		t.Errorf("%d deleted, %v", n, err)
	}
}

// The number of a deleted pairing code or device request is never given to another one.
func TestPrunedNumbersAreNotUsedAgain(t *testing.T) {
	s := open(t)
	create := func(name string) [2]int64 {
		t.Helper()
		p, _, err := s.CreatePairing("pepper", name, 15*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := s.CreateDeviceAuth("pepper", name, "", "192.0.2.1", 15*time.Minute, 5); err != nil {
			t.Fatal(err)
		}
		var d int64
		if err := s.DB().QueryRow(`SELECT MAX(id) FROM device_auth`).Scan(&d); err != nil {
			t.Fatal(err)
		}
		return [2]int64{p.ID, d}
	}
	last := create("tv")
	for _, name := range []string{"bedroom", "kitchen"} {
		if _, err := s.PruneSignins(30, time.Hour, time.Now().AddDate(0, 0, 31)); err != nil {
			t.Fatal(err)
		}
		next := create(name)
		if next[0] <= last[0] || next[1] <= last[1] {
			t.Errorf("%s: pairing code and device request %v after %v", name, next, last)
		}
		last = next
	}
	if _, err := s.PruneSignins(30, time.Hour, time.Now().AddDate(0, 0, 31)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PairingByID(1); err == nil {
		t.Error("the first pairing code is still there")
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
	const steps = 10
	for _, c := range []struct {
		table, insert, row string
		step               int
		prune              func(*Store) (int64, error)
	}{
		{"audit", `INSERT INTO audit(ts,ip,method,endpoint,status,ms,bytes_in,bytes_out) SELECT i,'','','',200,0,0,0 FROM n`, "old.id", pruneStep,
			func(s *Store) (int64, error) { return s.PruneAudit(1) }},
		{"account_sessions", `INSERT INTO account_sessions(last_seen,hash,user_id,csrf,created_at,expires_at) SELECT i,i,1,'',0,0 FROM n`, "old.last_seen", signinStep,
			func(s *Store) (int64, error) { return s.PruneSignins(30, time.Hour, time.Now()) }},
	} {
		t.Run(c.table, func(t *testing.T) {
			s := open(t)
			newAccount(t, s, "alice", "")
			if _, err := s.DB().Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?) `+c.insert, steps*c.step); err != nil {
				t.Fatal(err)
			}
			if _, err := s.DB().Exec(fmt.Sprintf(`CREATE TABLE seen(left_over INTEGER);
				CREATE TRIGGER slow_step AFTER DELETE ON %s WHEN %s%%%d=0 BEGIN SELECT sleep_ms(90); END`, c.table, c.row, c.step)); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { _, err := c.prune(s); done <- err }()
			for running := true; running; {
				select {
				case err := <-done:
					if err != nil {
						t.Fatal(err)
					}
					running = false
				default:
					if _, err := s.DB().Exec(`INSERT INTO seen SELECT COUNT(*) FROM ` + c.table); err != nil {
						t.Fatal(err)
					}
				}
			}
			var pauses int
			if err := s.DB().QueryRow(`SELECT COUNT(DISTINCT left_over) FROM seen WHERE left_over BETWEEN 1 AND ?`, steps*c.step-1).Scan(&pauses); err != nil {
				t.Fatal(err)
			}
			if pauses < steps/2 {
				t.Errorf("another writer got in after %d of %d steps", pauses, steps)
			}
		})
	}
}
