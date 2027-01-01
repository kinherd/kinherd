// SPDX-License-Identifier: Apache-2.0

package store

import (
	"strings"
	"sync"
	"testing"
	"time"
)

// plan is SQLite's query plan, one step per line.
func plan(t *testing.T, s *Store, q string, args ...any) string {
	t.Helper()
	rows, err := s.DB().Query(`EXPLAIN QUERY PLAN `+q, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var id, parent, x int
		var step string
		if err := rows.Scan(&id, &parent, &x, &step); err != nil {
			t.Fatal(err)
		}
		b.WriteString(step + "\n")
	}
	return b.String()
}

// The credits an owner has reserved come from the few open holds, never from every hold it ever had.
func TestOpenHoldsReadTheOpenIndex(t *testing.T) {
	s := open(t)
	for name, q := range map[string]string{
		"owner":   ownerSelect + ` WHERE o.id=?`,
		"balance": `SELECT o.id, ` + balanceCols + `, 0 FROM owners o WHERE o.id=?`,
		"buyer":   `SELECT ` + holdCols + ` FROM ` + openHolds + ` WHERE buyer_owner=? AND state='held' ORDER BY id DESC LIMIT 100`,
		"seller":  `SELECT buyer_owner FROM ` + openHolds + ` WHERE state='held' AND size_class<>'' AND seller_owner=?`,
	} {
		if p := plan(t, s, q, 1); !strings.Contains(p, "holds_open") || strings.Contains(p, "holds_buyer") || strings.Contains(p, "holds_seller") {
			t.Errorf("%s:\n%s", name, p)
		}
	}
	if p := plan(t, s, `SELECT o.id, `+balanceCols+`, 0 FROM owners o WHERE o.id=?`, 1); strings.Contains(p, "credit_entries") {
		t.Errorf("the balance reads every entry:\n%s", p)
	}
}

// The deliverer reads the waiting events only: new ones in order, then retries by due time.
func TestDueEventsOrderAndIndex(t *testing.T) {
	s := open(t)
	if p := plan(t, s, dueEvents, 1, 10); !strings.Contains(p, "events_due") || strings.Contains(p, "SCAN events") {
		t.Errorf("plan:\n%s", p)
	}
	now := time.Now()
	for _, id := range []string{"late retry", "early retry", "new 1", "new 2", "later", "done"} {
		if _, err := s.AddEvent(id, "t", 1, now, nil); err != nil {
			t.Fatal(err)
		}
	}
	_ = s.EventRetry(1, 500, now.Add(-time.Second))
	_ = s.EventRetry(2, 500, now.Add(-time.Minute))
	_ = s.EventRetry(5, 500, now.Add(time.Minute))
	_ = s.EventDelivered(6, 200, now)
	due, err := s.DueEvents(now, 10)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range due {
		got = append(got, e.ID)
	}
	if want := "new 1, new 2, early retry, late retry"; strings.Join(got, ", ") != want {
		t.Fatalf("due %v, want %s", got, want)
	}
}

// Connections are kept between requests, and each has the pragmas.
func TestConnectionsAreKept(t *testing.T) {
	s := open(t)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 200 {
				if _, err := s.Owner(HomeOwner); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	if n := s.DB().Stats().MaxIdleClosed; n != 0 {
		t.Errorf("%d connections closed and opened again", n)
	}
	var limit int
	if err := s.DB().QueryRow(`PRAGMA journal_size_limit`).Scan(&limit); err != nil || limit != 64<<20 {
		t.Errorf("journal_size_limit %d %v", limit, err)
	}
}
