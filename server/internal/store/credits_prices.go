// SPDX-License-Identifier: Apache-2.0

package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"kinherd.dev/hub/server/internal/credits"
)

// Price tables (docs/CREDITS.md, "Prices"): every pushed table is kept; the current one is the newest whose
// effectiveAt has passed.

const creditPricesSchema = `
CREATE TABLE IF NOT EXISTS credit_price_tables (
  id           INTEGER PRIMARY KEY,
  version      TEXT NOT NULL UNIQUE,
  body         TEXT NOT NULL,
  effective_at INTEGER NOT NULL,
  created_at   INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS credit_price_tables_effective ON credit_price_tables(effective_at, id);
`

// PriceTableRow is a stored price table.
type PriceTableRow struct {
	Table     credits.PriceTable
	Body      []byte // the canonical JSON (credits.PriceTable.JSON) that was stored
	CreatedAt time.Time
}

// PutPriceTable stores a table. It reports true when the same version was stored before with the same body
// (nothing changed) and fails with ErrDuplicate when the version exists with another body. It also records
// credits.prices.
func (s *Store) PutPriceTable(t credits.PriceTable, now time.Time) (bool, error) {
	t.EffectiveAt = t.EffectiveAt.UTC().Truncate(time.Millisecond) // the column keeps milliseconds
	body, err := json.Marshal(t.JSON())
	if err != nil {
		return false, err
	}
	dup := false
	err = s.ledgerTx(func(tx *sql.Tx) error {
		var old string
		switch err := tx.QueryRow(`SELECT body FROM credit_price_tables WHERE version=?`, t.Version).Scan(&old); {
		case err == nil:
			if old != string(body) {
				return ErrDuplicate
			}
			dup = true
			return nil
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		if _, err := tx.Exec(`INSERT INTO credit_price_tables(version,body,effective_at,created_at) VALUES(?,?,?,?)`,
			t.Version, string(body), t.EffectiveAt.UnixMilli(), now.UnixMilli()); err != nil {
			return err
		}
		_, err := addEventTx(tx, DerivedEventID(credits.EventPrices, t.Version), credits.EventPrices, credits.PlatformOwner, now,
			credits.PricesData{Version: t.Version, EffectiveAt: t.EffectiveAt, Models: len(t.Models), WelcomeGrant: t.Welcome})
		return err
	})
	return dup, err
}

// PriceTableByVersion is the stored table of one version; false when there is none.
func (s *Store) PriceTableByVersion(version string) (PriceTableRow, bool, error) {
	rows, err := s.priceTables(`WHERE version=?`, version)
	if err != nil || len(rows) == 0 {
		return PriceTableRow{}, false, err
	}
	return rows[0], true, nil
}

// CurrentPriceTable is the table in force at now; false when there is none.
func (s *Store) CurrentPriceTable(now time.Time) (PriceTableRow, bool, error) {
	rows, err := s.priceTables(`WHERE effective_at<=? ORDER BY effective_at DESC, id DESC LIMIT 1`, now.UnixMilli())
	if err != nil || len(rows) == 0 {
		return PriceTableRow{}, false, err
	}
	return rows[0], true, nil
}

// PriceTables are the newest stored tables, newest first.
func (s *Store) PriceTables(limit int) ([]PriceTableRow, error) {
	if limit <= 0 || limit > 1000 {
		limit = 10
	}
	return s.priceTables(`ORDER BY id DESC LIMIT ?`, limit)
}

func (s *Store) priceTables(where string, args ...any) ([]PriceTableRow, error) {
	rows, err := s.db.Query(`SELECT body,created_at FROM credit_price_tables `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PriceTableRow
	for rows.Next() {
		var body string
		var created int64
		if err := rows.Scan(&body, &created); err != nil {
			return nil, err
		}
		var j credits.TableJSON
		if err := json.Unmarshal([]byte(body), &j); err != nil {
			return nil, fmt.Errorf("price table: %w", err)
		}
		out = append(out, PriceTableRow{Table: j.Table(), Body: []byte(body), CreatedAt: time.UnixMilli(created).UTC()})
	}
	return out, rows.Err()
}
