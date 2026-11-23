// SPDX-License-Identifier: Apache-2.0

package server

import (
	"net/http"
	"time"

	"kinherd.dev/hub/server/internal/credits"
)

// Price tables (docs/CREDITS.md, "Prices"): GET|PUT /v1/admin/credits/prices and the current table for routing.

// adminCreditPrices serves GET and PUT /v1/admin/credits/prices.
func (s *Server) adminCreditPrices(w http.ResponseWriter, r *http.Request) {
	s.marketDisabled(w)
}

// priceTable is the table in force now; false when none was pushed (no priced listing is offered then).
func (s *Server) priceTable(now time.Time) (credits.PriceTable, bool) {
	return credits.PriceTable{}, false
}
