// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Migrations 1-9: the credits ledger (docs/CREDITS.md, "Ledger schema").

func init() {
	registerCreditMigration(1, "ledger kinds", migrateLedgerKinds)
	registerCreditMigration(2, "hold columns", migrateHoldColumns)
	registerCreditMigration(3, "opening balances", migrateOpeningBalances)
}

// ledgerKindRebuilds are the CHECK constraints migration 1 widens: the pending account kind, and the adjust,
// mature and reverse transaction kinds.
var ledgerKindRebuilds = []struct{ table, old, new, marker string }{
	{"ledger_accounts", `CHECK (kind IN ('wallet','platform','holds','issuance'))`,
		`CHECK (kind IN ('wallet','platform','holds','issuance','pending'))`, `'pending'`},
	{"ledger_tx", `CHECK (kind IN ('grant','reserve','capture','refund'))`,
		`CHECK (kind IN ('grant','reserve','capture','refund','adjust','mature','reverse'))`, `'mature'`},
}

// migrateLedgerKinds rebuilds ledger_accounts and ledger_tx with the wider kind CHECKs (SQLite cannot alter a
// CHECK in place), keeping every row and id. It runs on one connection with foreign keys off (ledger_entries
// points at both tables), in one immediate transaction, and refuses to commit unless foreign_key_check is clean.
// A table whose CREATE statement already has the new kinds (every database created since) is left alone.
func migrateLedgerKinds(db *sql.DB) error {
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	type rebuild struct{ table, create string }
	var todo []rebuild
	for _, r := range ledgerKindRebuilds {
		var create string
		if err := conn.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type='table' AND name=?`, r.table).Scan(&create); err != nil {
			return fmt.Errorf("%s: %w", r.table, err)
		}
		if strings.Contains(create, r.marker) {
			continue
		}
		if !strings.Contains(create, r.old) {
			return fmt.Errorf("%s: unexpected schema, kind CHECK not found", r.table)
		}
		todo = append(todo, rebuild{r.table, strings.Replace(create, r.old, r.new, 1)})
	}
	if len(todo) == 0 {
		return nil
	}
	if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys=OFF`); err != nil {
		return err
	}
	defer conn.ExecContext(ctx, `PRAGMA foreign_keys=ON`) //nolint:errcheck
	tx, err := conn.BeginTx(ctx, nil)                     // _txlock=immediate: BEGIN IMMEDIATE
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	for _, r := range todo {
		head := "CREATE TABLE " + r.table
		i := strings.Index(r.create, head)
		if i < 0 {
			head = `CREATE TABLE "` + r.table + `"`
			i = strings.Index(r.create, head)
		}
		if i < 0 {
			return fmt.Errorf("%s: unexpected CREATE statement", r.table)
		}
		newCreate := "CREATE TABLE " + r.table + "_new" + r.create[i+len(head):]
		var idx []string
		rows, err := tx.QueryContext(ctx, `SELECT sql FROM sqlite_master WHERE type='index' AND tbl_name=? AND sql IS NOT NULL`, r.table)
		if err != nil {
			return err
		}
		for rows.Next() {
			var q string
			if err := rows.Scan(&q); err != nil {
				rows.Close()
				return err
			}
			idx = append(idx, q)
		}
		rows.Close()
		for _, q := range []string{newCreate, `INSERT INTO ` + r.table + `_new SELECT * FROM ` + r.table, `DROP TABLE ` + r.table,
			`ALTER TABLE ` + r.table + `_new RENAME TO ` + r.table} {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return fmt.Errorf("%s: %w", r.table, err)
			}
		}
		for _, q := range idx {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return fmt.Errorf("%s index: %w", r.table, err)
			}
		}
	}
	rows, err := tx.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return err
	}
	bad := rows.Next()
	rows.Close()
	if bad {
		return fmt.Errorf("foreign_key_check is not clean after the rebuild")
	}
	return tx.Commit()
}

// migrateHoldColumns adds the credit hold columns (size class, price table version, node key).
func migrateHoldColumns(db *sql.DB) error {
	for _, c := range []struct{ column, def string }{
		{"size_class", "TEXT NOT NULL DEFAULT ''"},
		{"price_version", "TEXT NOT NULL DEFAULT ''"},
		{"node_key", "INTEGER NOT NULL DEFAULT 0"},
	} {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('holds') WHERE name=?`, c.column).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			if _, err := db.Exec(`ALTER TABLE holds ADD COLUMN ` + c.column + ` ` + c.def); err != nil {
				return fmt.Errorf("holds.%s: %w", c.column, err)
			}
		}
	}
	return nil
}

// migrateOpeningBalances gives every owner whose balance (wallet + open holds + pending) differs from the sum of
// its credit entries one adjustment entry for the difference (ref open:<owner>, reason "opening balance"), and the
// platform (owner 0) one for its fee account, so a database from before the credits ledger satisfies CreditCheck.
// No ledger movement: the balances are already there.
func migrateOpeningBalances(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	rows, err := tx.Query(`SELECT o.id,
		COALESCE((SELECT balance FROM ledger_accounts a WHERE a.kind='wallet' AND a.owner_id=o.id),0)
		+ COALESCE((SELECT SUM(amount-captured) FROM holds h WHERE h.buyer_owner=o.id AND h.state='held'),0)
		+ COALESCE((SELECT balance FROM ledger_accounts a WHERE a.kind='pending' AND a.owner_id=o.id),0)
		- COALESCE((SELECT SUM(amount) FROM credit_entries e WHERE e.owner_id=o.id),0)
		FROM (SELECT id FROM owners UNION SELECT owner_id FROM ledger_accounts WHERE kind IN ('wallet','pending')
		      UNION SELECT buyer_owner FROM holds WHERE state='held') o WHERE o.id<>0
		UNION ALL
		SELECT 0, COALESCE((SELECT balance FROM ledger_accounts WHERE kind='platform' AND owner_id=0),0)
		- COALESCE((SELECT SUM(amount) FROM credit_entries WHERE owner_id=0),0)`)
	if err != nil {
		return err
	}
	type diff struct{ owner, amount int64 }
	var ds []diff
	for rows.Next() {
		var d diff
		if err := rows.Scan(&d.owner, &d.amount); err != nil {
			rows.Close()
			return err
		}
		if d.amount != 0 {
			ds = append(ds, d)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	for _, d := range ds {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO credit_entries(ref,kind,owner_id,amount,reason,actor,created_at) VALUES(?,'adjustment',?,?,'opening balance','migration',?)`,
			"open:"+strconv.FormatInt(d.owner, 10), d.owner, d.amount, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}
