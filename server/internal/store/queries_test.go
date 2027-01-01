// SPDX-License-Identifier: Apache-2.0

package store

import (
	"strings"
	"testing"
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
