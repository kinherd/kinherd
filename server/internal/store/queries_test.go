// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/credits"
)

// plan is SQLite's query plan, one step per line.
func plan(t *testing.T, s *Store, q string) string {
	t.Helper()
	rows, err := s.DB().Query(`EXPLAIN QUERY PLAN `+q, make([]any, strings.Count(q, "?"))...)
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
		"balance": balanceSelect,
		"buyer":   buyerOpenHolds,
		"seller":  sellerOpenHolds,
	} {
		if p := plan(t, s, q); !strings.Contains(p, "holds_open") || strings.Contains(p, "holds_buyer") || strings.Contains(p, "holds_seller") {
			t.Errorf("%s:\n%s", name, p)
		}
	}
	if p := plan(t, s, balanceSelect); strings.Contains(p, "credit_entries") {
		t.Errorf("the balance reads every entry:\n%s", p)
	}
}

// Without pending credits the next release is not looked up. The answer is the same either way, so the test adds a lot
// of 0 credits, which the schema refuses: only that query would find it.
func TestNoPendingCreditsNoReleaseLookup(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	c, err := s.DB().Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	add := func(entry, amount int) {
		t.Helper()
		if _, err := c.ExecContext(ctx, `INSERT INTO credit_pending(entry_id,owner_id,amount,release_at,state) VALUES(?,?,?,1000,'pending')`,
			entry, HomeOwner, amount); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.ExecContext(ctx, `PRAGMA ignore_check_constraints=ON; PRAGMA foreign_keys=OFF`); err != nil {
		t.Fatal(err)
	}
	add(1, 0)
	sum, err := s.CreditSummary(HomeOwner, credits.EarnPolicy{}, time.Now())
	if err != nil || sum.NextAvailableAt != nil {
		t.Fatalf("looked up with nothing pending: %v %v", sum.NextAvailableAt, err)
	}
	add(2, 5)
	sum, err = s.CreditSummary(HomeOwner, credits.EarnPolicy{}, time.Now())
	if err != nil || sum.Pending != 5 || sum.NextAvailableAt == nil {
		t.Fatalf("5 pending: %+v %v", sum, err)
	}
}

// The deliverer reads the waiting events only: new ones in order, then retries by due time.
func TestDueEventsOrderAndIndex(t *testing.T) {
	s := open(t)
	if p := plan(t, s, dueEvents); !strings.Contains(p, "events_due") || strings.Contains(p, "SCAN events") {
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
	var temp int // 2 = memory: a read-only container has no folder for temporary files
	if err := s.DB().QueryRow(`PRAGMA temp_store`).Scan(&temp); err != nil || temp != 2 {
		t.Errorf("temp_store %d %v, want 2", temp, err)
	}
}
