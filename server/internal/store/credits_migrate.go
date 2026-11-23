// SPDX-License-Identifier: Apache-2.0

package store

import (
	"database/sql"
	"fmt"
	"sort"
	"strconv"
	"sync"
)

// Numbered migrations of the credits ledger. Each runs once, in ascending order, after the schema and the other
// migrations; a meta row migrate.credits.<n> records that it ran. Numbers are reserved per part of the feature:
// 1-9 the ledger (credits_migrate_ledger.go), 10-19 the market (credits_migrate_market.go), 20-29 the account
// pages (credits_migrate_account.go). A migration must be safe on a database that never used the marketplace.

type creditMigration struct {
	n    int
	name string
	fn   func(db *sql.DB) error
}

var (
	creditMigrationsMu sync.Mutex
	creditMigrations   []creditMigration
)

// registerCreditMigration adds migration n (from an init function).
func registerCreditMigration(n int, name string, fn func(db *sql.DB) error) {
	creditMigrationsMu.Lock()
	defer creditMigrationsMu.Unlock()
	for _, m := range creditMigrations {
		if m.n == n {
			panic(fmt.Sprintf("credits migration %d registered twice (%s, %s)", n, m.name, name))
		}
	}
	creditMigrations = append(creditMigrations, creditMigration{n, name, fn})
}

func migrateCredits(db *sql.DB) error {
	creditMigrationsMu.Lock()
	ms := append([]creditMigration(nil), creditMigrations...)
	creditMigrationsMu.Unlock()
	sort.Slice(ms, func(i, j int) bool { return ms[i].n < ms[j].n })
	for _, m := range ms {
		k := "migrate.credits." + strconv.Itoa(m.n)
		var done int
		if err := db.QueryRow(`SELECT COUNT(*) FROM meta WHERE k=?`, k).Scan(&done); err != nil {
			return err
		}
		if done > 0 {
			continue
		}
		if err := m.fn(db); err != nil {
			return fmt.Errorf("credits migration %d (%s): %w", m.n, m.name, err)
		}
		if _, err := db.Exec(`INSERT INTO meta(k,v) VALUES(?,?) ON CONFLICT(k) DO NOTHING`, k, m.name); err != nil {
			return err
		}
	}
	return nil
}
