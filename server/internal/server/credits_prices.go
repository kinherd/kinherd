// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/store"
)

// Price tables (docs/CREDITS.md, "Prices"): GET|PUT /v1/admin/credits/prices and the current table for routing.

// priceCacheFor is how long priceTable keeps the current table before reading it again (a PUT clears it at once).
const priceCacheFor = 10 * time.Second

// adminCreditPrices serves GET and PUT /v1/admin/credits/prices. A table may be pushed while credits mode is off,
// so the operator's billing can push before the mode is turned on.
func (s *Server) adminCreditPrices(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		row, ok, err := s.prices.CurrentPriceTable(time.Now())
		if err != nil {
			apierr.Write(w, apierr.Unavailable, "could not read the price table; try again")
			return
		}
		if !ok {
			apierr.Write(w, apierr.NotFound, "no price table is in force on this hub")
			return
		}
		tables := []map[string]any{}
		if rows, err := s.prices.PriceTables(10); err == nil {
			for _, x := range rows {
				tables = append(tables, map[string]any{"version": x.Table.Version, "effectiveAt": x.Table.EffectiveAt})
			}
		}
		j := row.Table.JSON()
		writeJSON(w, 200, map[string]any{"version": j.Version, "effectiveAt": j.EffectiveAt, "sizeMultipliers": j.SizeMultipliers,
			"maxPrice": j.MaxPrice, "welcomeGrant": j.WelcomeGrant, "models": j.Models, "prices": row.Table.PricesOf(), "tables": tables})
	case http.MethodPut:
		body, ok := readBody(w, r, credits.MaxTableBody, apierr.Write)
		if !ok {
			return
		}
		now := time.Now()
		lo, hi := credits.FromFloat(s.cfg.Market.MinPrice), credits.FromFloat(s.cfg.Market.MaxPrice)
		t, err := credits.ParseTable(body, lo, hi, now)
		if err != nil {
			apierr.Write(w, apierr.BadRequest, err.Error())
			return
		}
		if !hasEffectiveAt(body) { // a push without effectiveAt keeps the stored one: pushing the same table again is a duplicate
			if old, found, err := s.st.PriceTableByVersion(t.Version); err == nil && found {
				t.EffectiveAt = old.Table.EffectiveAt
			}
		}
		dup, err := s.prices.PutPriceTable(t, now)
		switch {
		case errors.Is(err, store.ErrDuplicate):
			apierr.Write(w, apierr.Conflict, "version "+t.Version+" was stored before with other content; push a new version")
			return
		case err != nil:
			slog.Error("storing the price table failed", "version", t.Version, "err", err)
			apierr.Write(w, apierr.Unavailable, "could not store the price table; try again")
			return
		}
		s.invalidatePrices()
		s.creditsNudge()
		writeJSON(w, 200, map[string]any{"version": t.Version, "effectiveAt": t.EffectiveAt.Truncate(time.Millisecond), "duplicate": dup,
			"prices": t.PricesOf()})
	default:
		notAllowed(w, "GET, PUT", false)
	}
}

// hasEffectiveAt reports whether a pushed body names effectiveAt (ParseTable has checked the body already).
func hasEffectiveAt(body []byte) bool {
	var m map[string]json.RawMessage
	if json.NewDecoder(bytes.NewReader(body)).Decode(&m) != nil {
		return false
	}
	v, ok := m["effectiveAt"]
	return ok && string(v) != "null"
}

// priceTable is the table in force now; false when none was pushed (no priced listing is offered then).
func (s *Server) priceTable(now time.Time) (credits.PriceTable, bool) {
	c := &s.mcache
	c.mu.Lock()
	if !c.pricesExp.IsZero() && now.Before(c.pricesExp) {
		t, ok := c.prices, c.pricesOK
		c.mu.Unlock()
		return t, ok
	}
	c.mu.Unlock()
	row, ok, err := s.prices.CurrentPriceTable(now)
	if err != nil {
		slog.Error("reading the price table failed", "err", err)
		return credits.PriceTable{}, false // not cached: the next call tries again
	}
	c.mu.Lock()
	c.prices, c.pricesOK, c.pricesExp = row.Table, ok, now.Add(priceCacheFor)
	c.mu.Unlock()
	return row.Table, ok
}

// invalidatePrices drops the cached table (after a PUT).
func (s *Server) invalidatePrices() {
	s.mcache.mu.Lock()
	s.mcache.prices, s.mcache.pricesOK, s.mcache.pricesExp = credits.PriceTable{}, false, time.Time{}
	s.mcache.mu.Unlock()
}
