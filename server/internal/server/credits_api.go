// SPDX-License-Identifier: Apache-2.0

package server

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/store"
)

// creditsReport serves POST /v1/credits/reports (docs/CREDITS.md, "Reports"): a client key reports a request of its own.
func (s *Server) creditsReport(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	if p.Kind != store.KindClient {
		apierr.Write(w, apierr.Forbidden, "only the client key that made the request can report it")
		return
	}
	var in struct {
		Request string `json:"request"`
		Reason  string `json:"reason"`
	}
	if !decodeCredits(w, r, &in) {
		return
	}
	now := time.Now()
	d, dup, err := s.st.ReportRequest(p.Owner, p.KeyID, in.Request, in.Reason, now)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		apierr.Write(w, apierr.NotFound, fmt.Sprintf("this key made no request with this X-Request-ID that can be reported: one that another account's device answered for credits in the last %d days. A request without an answer cost nothing", pairDetailDays))
	case errors.Is(err, store.ErrReportLimit):
		w.Header().Set("Retry-After", strconv.Itoa(untilTomorrow(now)))
		apierr.Write(w, apierr.QuotaExceeded, fmt.Sprintf("an account can report %d uses per UTC day", credits.ReportsPerDay))
	case err != nil:
		creditsFail(w, err)
	default:
		s.creditsNudge()
		writeJSON(w, 200, map[string]any{"report": d.Report, "entry": d.Entry, "reason": d.Reason, "at": d.At, "duplicate": dup})
	}
}

// untilTomorrow is the seconds until the next UTC day.
func untilTomorrow(now time.Time) int {
	return int(now.UTC().Truncate(24*time.Hour).Add(24*time.Hour).Sub(now)/time.Second) + 1
}

// creditsStop serves POST /v1/credits/stop (docs/CREDITS.md, "Stop offering everything").
func (s *Server) creditsStop(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	if p.Kind != auth.KindAdmin && !hasScope(p, ScopeListingsWrite) {
		apierr.Write(w, apierr.Forbidden, "only the admin or a client key with scope "+ScopeListingsWrite+" may end the account's offers")
		return
	}
	owner, ok := s.ownerScope(w, r, p)
	if !ok {
		return
	}
	ls, err := s.st.StopOffering(owner, time.Now())
	if err != nil {
		slog.Error("ending an account's offers failed", "owner", owner, "err", err)
		apierr.Write(w, apierr.Unavailable, "could not store the listings; try again")
		return
	}
	writeJSON(w, 200, map[string]any{"owner": owner, "stopped": ls})
}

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
	if post := map[string]func(http.ResponseWriter, *http.Request, *auth.Principal){"/v1/credits/reports": s.creditsReport, "/v1/credits/stop": s.creditsStop}[path]; post != nil {
		if r.Method != http.MethodPost {
			notAllowed(w, "POST", false)
			return
		}
		post(w, r, p)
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
		sum, err := s.led().CreditSummary(owner, s.earnPolicy(), now)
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
		rows, err := s.led().CreditEntries(owner, before, limit)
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
		d, err := s.led().CreditDaily(owner, now.UTC().AddDate(0, 0, -(days-1)))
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
