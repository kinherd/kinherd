// SPDX-License-Identifier: Apache-2.0

package store

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// openJSONL is open with an audit JSONL file.
func openJSONL(t *testing.T) (*Store, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := Open(filepath.Join(dir, "hub.db"), filepath.Join(dir, "audit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, filepath.Join(dir, "audit.jsonl")
}

// lockWrites holds the database's write lock until the returned function is called.
func lockWrites(t *testing.T, s *Store) (unlock func()) {
	t.Helper()
	tx, err := s.DB().Begin()
	if err != nil {
		t.Fatal(err)
	}
	return func() { tx.Rollback() } //nolint:errcheck
}

func rows(t *testing.T, s *Store, where string) (n int) {
	t.Helper()
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM audit WHERE ` + where).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func lines(t *testing.T, file string) int {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return bytes.Count(b, []byte("\n"))
}

// Entries recorded while another writer keeps the lock for longer than a try waits are stored afterwards, once.
func TestAuditWaitsForTheWriteLock(t *testing.T) {
	t.Parallel()
	s, file := openJSONL(t)
	unlock := lockWrites(t, s)
	const n = 2000
	for range n {
		s.Record(Entry{Time: time.Now(), Key: "app", Model: "m", Status: 200})
	}
	time.Sleep(5500 * time.Millisecond) // longer than the busy timeout: one try has failed
	s.Record(Entry{Time: time.Now(), Key: "app", Model: "m", Status: 200})
	unlock()
	s.Flush()
	s.Flush() // the first may have met a try that was under way
	if got, l := rows(t, s, "1"), lines(t, file); got != n+1 || l != n+1 || s.Dropped() != 0 {
		t.Errorf("%d stored, %d lines, %d dropped; want %d, %d, 0", got, l, s.Dropped(), n+1, n+1)
	}
	if u := usageOf(t, s, "app"); u != n+1 {
		t.Errorf("usage counts %d requests", u)
	}
}

// What the database does not take before the hub stops is counted as dropped.
func TestAuditCountsWhatIsLostAtClose(t *testing.T) {
	t.Parallel()
	s, _ := openJSONL(t)
	unlock := lockWrites(t, s)
	defer unlock()
	for range 700 {
		s.Record(Entry{Time: time.Now(), Status: 200})
	}
	s.w.close()
	if s.Dropped() != 700 {
		t.Errorf("dropped %d of 700", s.Dropped())
	}
}

// Entries the database refuses do not hold the others up: they are written one by one, and only those are lost.
func TestAuditLeavesOutWhatIsRefused(t *testing.T) {
	s, file := openJSONL(t)
	if _, err := s.DB().Exec(`CREATE TRIGGER refuse BEFORE INSERT ON audit WHEN NEW.model='bad' BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	for i := range 1000 {
		m := "good"
		if i%100 < 2 {
			m = "bad"
		}
		s.Record(Entry{Time: time.Now(), Key: "app", Model: m, Status: 200})
	}
	for range 2 * auditTries {
		s.Flush()
	}
	if got, l := rows(t, s, "1"), lines(t, file); got != 980 || l != 1000 || s.Dropped() != 20 {
		t.Errorf("%d stored, %d lines, %d dropped; want 980, 1000, 20", got, l, s.Dropped())
	}
	// When the database refuses everything, the fault is not the entries': they wait.
	if _, err := s.DB().Exec(`DROP TRIGGER refuse; CREATE TRIGGER refuse BEFORE INSERT ON audit BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	for range 100 {
		s.Record(Entry{Time: time.Now(), Model: "later", Status: 200})
	}
	for range 2 * auditTries {
		s.Flush()
	}
	if _, err := s.DB().Exec(`DROP TRIGGER refuse`); err != nil {
		t.Fatal(err)
	}
	s.Flush()
	if got := rows(t, s, "model='later'"); got != 100 || s.Dropped() != 20 {
		t.Errorf("%d of 100 stored, %d dropped", got, s.Dropped())
	}
}

// While the database takes nothing, the newest entries are kept and the rest is counted.
func TestAuditKeepsABoundedQueue(t *testing.T) {
	w := &writer{}
	for range auditKeep + 10 {
		w.take(Entry{})
	}
	if len(w.batch) != auditKeep || w.dropped.Load() != 10 {
		t.Errorf("%d kept, %d dropped", len(w.batch), w.dropped.Load())
	}
}

func usageOf(t *testing.T, s *Store, key string) (n int64) {
	t.Helper()
	if err := s.DB().QueryRow(`SELECT COALESCE(SUM(requests),0) FROM usage_daily WHERE key_name=?`, key).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
