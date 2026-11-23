// SPDX-License-Identifier: Apache-2.0

package store

import (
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
	return false, ErrNotBuilt
}

// CurrentPriceTable is the table in force at now; false when there is none.
func (s *Store) CurrentPriceTable(now time.Time) (PriceTableRow, bool, error) {
	return PriceTableRow{}, false, nil
}

// PriceTables are the newest stored tables, newest first.
func (s *Store) PriceTables(limit int) ([]PriceTableRow, error) { return nil, ErrNotBuilt }
