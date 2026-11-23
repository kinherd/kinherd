// SPDX-License-Identifier: Apache-2.0

package server

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/store"
)

// creditsAPI serves GET /v1/credits, /v1/credits/history and /v1/credits/daily (docs/CREDITS.md, "Owner API"):
// the caller's owner's balance, entries and daily spend and earnings.
func (s *Server) creditsAPI(w http.ResponseWriter, r *http.Request, p *auth.Principal, path string) {
	if p.Kind == store.KindNode {
		apierr.Write(w, apierr.Forbidden, "a device key cannot read an account's credits")
		return
	}
	if !s.creditsMode() {
		apierr.Write(w, apierr.MarketDisabled, "credits are off on this hub (market.enabled and market.priceTable)")
		return
	}
	if r.Method != http.MethodGet {
		apierr.Write(w, apierr.MethodNotAllowed, "GET only")
		return
	}
	owner, ok := s.ownerScope(w, r, p)
	if !ok {
		return
	}
	now := time.Now()
	fail := func(err error) {
		if errors.Is(err, store.ErrNotBuilt) {
			apierr.Write(w, apierr.Unavailable, "the credits ledger is not available")
			return
		}
		apierr.Write(w, apierr.Internal, "credits query failed")
	}
	switch path {
	case "/v1/credits":
		sum, err := s.ledger.CreditSummary(owner, s.earnPolicy(), now)
		if err != nil {
			fail(err)
			return
		}
		out := map[string]any{"owner": owner, "available": sum.Available, "held": sum.Held, "pending": sum.Pending,
			"frozen": sum.Frozen, "nextAvailableAt": sum.NextAvailableAt, "earnedToday": sum.EarnedToday,
			"earnCap": sum.EarnCap, "feePercent": float64(s.feeBps()) / 100, "priceVersion": "",
			"prices": map[string]credits.Prices{}}
		if t, ok := s.priceTable(now); ok {
			out["priceVersion"], out["prices"] = t.Version, t.PricesOf()
		}
		writeJSON(w, 200, out)
	case "/v1/credits/history":
		before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit < 1 || limit > 200 {
			limit = 50
		}
		rows, err := s.ledger.CreditEntries(owner, before, limit)
		if err != nil {
			fail(err)
			return
		}
		out := make([]creditEntryView, 0, len(rows))
		for _, e := range rows {
			out = append(out, toCreditEntryView(e))
		}
		var next any
		if len(rows) == limit {
			next = rows[len(rows)-1].ID
		}
		writeJSON(w, 200, map[string]any{"entries": out, "next": next})
	case "/v1/credits/daily":
		days, _ := strconv.Atoi(r.URL.Query().Get("days"))
		if days < 1 || days > 366 {
			days = 30
		}
		d, err := s.ledger.CreditDaily(owner, now.UTC().AddDate(0, 0, -(days-1)))
		if err != nil {
			fail(err)
			return
		}
		if d.Spend == nil {
			d.Spend = []store.CreditSpendDay{}
		}
		if d.Earn == nil {
			d.Earn = []store.CreditEarnDay{}
		}
		writeJSON(w, 200, map[string]any{"days": days, "spend": d.Spend, "earn": d.Earn})
	default:
		apierr.Write(w, apierr.NotFound, "no such route")
	}
}

// creditEntryView is an entry as its owner sees it: never the other account of a settlement, the ref, actor or memo.
type creditEntryView struct {
	ID          int64             `json:"id"`
	At          time.Time         `json:"at"`
	Kind        string            `json:"kind"`
	Amount      credits.Micro     `json:"amount"`
	Model       string            `json:"model,omitempty"`
	SizeClass   credits.SizeClass `json:"sizeClass,omitempty"`
	Node        string            `json:"node,omitempty"`
	State       string            `json:"state,omitempty"`
	AvailableAt *time.Time        `json:"availableAt,omitempty"`
	Tag         string            `json:"tag,omitempty"`
	Reason      string            `json:"reason,omitempty"`
}

func toCreditEntryView(e store.CreditEntry) creditEntryView {
	o := creditEntryView{ID: e.ID, At: e.CreatedAt, Kind: e.Kind, Amount: e.Amount, Model: e.Model, SizeClass: e.SizeClass,
		State: e.LotState, AvailableAt: e.AvailableAt, Tag: e.Tag, Reason: e.Reason}
	if e.Kind == credits.KindEarn { // the serving device is the owner's own
		o.Node = e.Node
	}
	return o
}
