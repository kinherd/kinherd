// SPDX-License-Identifier: Apache-2.0

package server

import (
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/jsonobj"
	"kinherd.dev/hub/server/internal/store"
)

// adminCredits serves /v1/admin/credits[/…] (docs/CREDITS.md, "Admin API"); path is what follows /credits.
// /prices is the market's (credits_prices.go). The dispatcher has checked the admin key or the operator scope.
func (s *Server) adminCredits(w http.ResponseWriter, r *http.Request, path string) {
	if path == "/prices" {
		s.adminCreditPrices(w, r)
		return
	}
	if !s.creditsMode() {
		apierr.Write(w, apierr.MarketDisabled, "credits are off on this hub (market.enabled and market.priceTable)")
		return
	}
	get, post := r.Method == http.MethodGet, r.Method == http.MethodPost
	switch {
	case path == "":
		if !get {
			notAllowed(w, "GET", false)
			return
		}
		s.adminCreditStatus(w)
	case path == "/entries":
		if !get {
			notAllowed(w, "GET", false)
			return
		}
		s.adminCreditEntries(w, r)
	case path == "/balances":
		if !get {
			notAllowed(w, "GET", false)
			return
		}
		s.adminCreditBalances(w, r)
	case path == "/grants":
		if !post {
			notAllowed(w, "POST", false)
			return
		}
		s.adminCreditGrant(w, r)
	case path == "/adjustments":
		if !post {
			notAllowed(w, "POST", false)
			return
		}
		s.adminCreditAdjust(w, r)
	case path == "/reversals":
		if !post {
			notAllowed(w, "POST", false)
			return
		}
		s.adminCreditReverse(w, r)
	case path == "/freezes":
		switch {
		case get:
			fs, err := s.led().CreditFreezes(r.URL.Query().Get("active") == "1", queryInt(r, "limit", 100))
			if err != nil {
				creditsFail(w, err)
				return
			}
			writeJSON(w, 200, map[string]any{"freezes": fs})
		case post:
			s.adminCreditFreeze(w, r)
		default:
			notAllowed(w, "GET, POST", false)
		}
	case strings.HasPrefix(path, "/freezes/") && strings.HasSuffix(path, "/lift"):
		id, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(path, "/freezes/"), "/lift"), 10, 64)
		if err != nil || id <= 0 {
			apierr.Write(w, apierr.NotFound, "unknown endpoint "+trunc(r.URL.Path, 80))
			return
		}
		if !post {
			notAllowed(w, "POST", false)
			return
		}
		s.adminCreditLift(w, r, id)
	case path == "/reports":
		if !get {
			notAllowed(w, "GET", false)
			return
		}
		s.adminCreditReports(w, r)
	case path == "/canary":
		switch {
		case get:
			rs, err := s.led().CanaryResults(queryInt(r, "limit", 100))
			if err != nil {
				creditsFail(w, err)
				return
			}
			writeJSON(w, 200, map[string]any{"results": rs})
		case post:
			s.adminCreditCanary(w, r)
		default:
			notAllowed(w, "GET, POST", false)
		}
	default:
		apierr.Write(w, apierr.NotFound, "unknown endpoint "+trunc(strings.TrimSpace(r.URL.Path), 80))
	}
}

// creditsFail maps a ledger error to the API's answer.
func creditsFail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrCreditInput):
		apierr.Write(w, apierr.BadRequest, strings.TrimPrefix(err.Error(), store.ErrCreditInput.Error()+": "))
	case errors.Is(err, sql.ErrNoRows):
		apierr.Write(w, apierr.NotFound, "no such owner, entry, freeze or node")
	case errors.Is(err, store.ErrNotReversible):
		apierr.Write(w, apierr.Conflict, err.Error())
	case errors.Is(err, store.ErrRefConflict):
		apierr.Write(w, apierr.Conflict, err.Error())
	case errors.Is(err, store.ErrInsufficient):
		apierr.Write(w, apierr.InsufficientCredits, "the adjustment takes more than the owner's available credits")
	default:
		apierr.Write(w, apierr.Unavailable, "the credits ledger is unavailable")
	}
}

// queryInt is an integer query parameter (def when absent or not a number).
func queryInt(r *http.Request, name string, def int) int {
	if v, err := strconv.Atoi(r.URL.Query().Get(name)); err == nil {
		return v
	}
	return def
}

// decodeCredits reads a strict JSON body (unknown fields refused) into v.
func decodeCredits(w http.ResponseWriter, r *http.Request, v any) bool {
	body, ok := readBody(w, r, 8<<10, apierr.Write)
	if !ok {
		return false
	}
	if err := jsonobj.DecodeStrict(body, v); err != nil {
		apierr.Write(w, apierr.BadRequest, "body: "+err.Error())
		return false
	}
	return true
}

// checkFields refuses an empty or over-long required text field (ref 1..128, the others 1..200).
func checkFields(w http.ResponseWriter, fields ...[2]string) bool {
	for _, f := range fields {
		max := 200
		if f[0] == "ref" {
			max = 128
		}
		if v := f[1]; v == "" || len(v) > max || strings.TrimSpace(v) != v {
			apierr.Write(w, apierr.BadRequest, f[0]+": required, 1-"+strconv.Itoa(max)+" characters")
			return false
		}
	}
	return true
}

func (s *Server) adminCreditStatus(w http.ResponseWriter) {
	issued, held, pending, platform, err := s.st.CreditTotals()
	if err != nil {
		creditsFail(w, err)
		return
	}
	check := "ok"
	if err := s.led().CreditCheck(); err != nil {
		check = err.Error()
	}
	t, hasTable := s.priceTable(time.Now())
	m := s.cfg.Market
	writeJSON(w, 200, map[string]any{
		"enabled":      s.creditsMode(),
		"priceTable":   hasTable,
		"priceVersion": t.Version,
		"feePercent":   float64(s.feeBps()) / 100,
		"platform":     platform,
		"issued":       issued,
		"held":         held,
		"pending":      pending,
		"ledger":       check,
		"policy": map[string]any{
			"pendingHours":     m.EarnPendingHours,
			"pendingYoungDays": m.EarnPendingYoungDays,
			"youngAccountDays": m.YoungAccountDays,
			"maxEarnPerDay":    credits.FromFloat(m.MaxEarnPerDay),
			"pairSharePercent": m.PairSharePercent,
			"nodeInFlight":     m.NodeInFlight,
		},
	})
}

func (s *Server) adminCreditEntries(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	after, owner := int64(0), store.AllOwners
	if v := q.Get("after"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			apierr.Write(w, apierr.BadRequest, "after: an entry id")
			return
		}
		after = n
	}
	if v := q.Get("owner"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			apierr.Write(w, apierr.BadRequest, "owner: an owner id (0 for the platform)")
			return
		}
		owner = n
	}
	limit := queryInt(r, "limit", 500)
	if limit < 1 || limit > 1000 {
		apierr.Write(w, apierr.BadRequest, "limit: 1-1000")
		return
	}
	es, err := s.led().CreditEntriesAfter(after, limit, owner)
	if err != nil {
		creditsFail(w, err)
		return
	}
	var next any
	if len(es) > 0 {
		next = es[len(es)-1].ID
	}
	writeJSON(w, 200, map[string]any{"entries": es, "next": next})
}

func (s *Server) adminCreditReports(w http.ResponseWriter, r *http.Request) {
	after := int64(0)
	if v := r.URL.Query().Get("after"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			apierr.Write(w, apierr.BadRequest, "after: a report id")
			return
		}
		after = n
	}
	limit := queryInt(r, "limit", 500)
	if limit < 1 || limit > 1000 {
		apierr.Write(w, apierr.BadRequest, "limit: 1-1000")
		return
	}
	rs, err := s.st.CreditReports(after, limit)
	if err != nil {
		creditsFail(w, err)
		return
	}
	var next any
	if len(rs) > 0 {
		next = rs[len(rs)-1].Report
	}
	writeJSON(w, 200, map[string]any{"reports": rs, "next": next})
}

func (s *Server) adminCreditBalances(w http.ResponseWriter, r *http.Request) {
	after := int64(-1) // the first page starts with the platform (owner 0)
	if v := r.URL.Query().Get("after"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < -1 {
			apierr.Write(w, apierr.BadRequest, "after: an owner id")
			return
		}
		after = n
	}
	limit := queryInt(r, "limit", 500)
	if limit < 1 || limit > 1000 {
		apierr.Write(w, apierr.BadRequest, "limit: 1-1000")
		return
	}
	bs, err := s.led().CreditBalances(after, limit)
	if err != nil {
		creditsFail(w, err)
		return
	}
	var next any
	if len(bs) > 0 {
		next = bs[len(bs)-1].Owner
	}
	writeJSON(w, 200, map[string]any{"balances": bs, "next": next})
}

func (s *Server) adminCreditGrant(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Owner   int64         `json:"owner"`
		Credits credits.Micro `json:"credits"`
		Ref     string        `json:"ref"`
		Tag     string        `json:"tag"`
		Memo    string        `json:"memo"`
		Actor   string        `json:"actor"`
	}
	if !decodeCredits(w, r, &in) || !checkFields(w, [2]string{"ref", in.Ref}, [2]string{"actor", in.Actor}) {
		return
	}
	if in.Credits <= 0 || in.Credits > credits.Max || in.Owner <= 0 || len(in.Tag) > 32 || len(in.Memo) > 200 {
		apierr.Write(w, apierr.BadRequest, `body: {"owner", "credits": more than 0, "ref", "actor", "tag"?, "memo"?}`)
		return
	}
	if in.Tag == "" {
		in.Tag = credits.TagOperator
	}
	e, dup, err := s.led().GrantCredits(store.CreditGrant{Owner: in.Owner, Amount: in.Credits, Ref: in.Ref, Tag: in.Tag, Memo: in.Memo, Actor: in.Actor}, time.Now())
	if err != nil {
		creditsFail(w, err)
		return
	}
	s.creditsNudge()
	writeJSON(w, 200, map[string]any{"entry": e, "duplicate": dup})
}

func (s *Server) adminCreditAdjust(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Owner   int64         `json:"owner"`
		Credits credits.Micro `json:"credits"`
		Reason  string        `json:"reason"`
		Actor   string        `json:"actor"`
		Ref     string        `json:"ref"`
	}
	if !decodeCredits(w, r, &in) || !checkFields(w, [2]string{"ref", in.Ref}, [2]string{"reason", in.Reason}, [2]string{"actor", in.Actor}) {
		return
	}
	if in.Credits == 0 || in.Credits > credits.Max || in.Credits < -credits.Max || in.Owner <= 0 {
		apierr.Write(w, apierr.BadRequest, `body: {"owner", "credits": signed, not 0, "reason", "actor", "ref"}`)
		return
	}
	es, dup, err := s.led().AdjustCredits(store.CreditAdjustment{Owner: in.Owner, Amount: in.Credits, Ref: in.Ref, Reason: in.Reason, Actor: in.Actor}, time.Now())
	if err != nil {
		creditsFail(w, err)
		return
	}
	s.creditsNudge()
	writeJSON(w, 200, map[string]any{"entries": es, "duplicate": dup})
}

func (s *Server) adminCreditReverse(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Entry  int64  `json:"entry"`
		Reason string `json:"reason"`
		Actor  string `json:"actor"`
		Ref    string `json:"ref"`
	}
	if !decodeCredits(w, r, &in) || !checkFields(w, [2]string{"ref", in.Ref}, [2]string{"reason", in.Reason}, [2]string{"actor", in.Actor}) {
		return
	}
	if in.Entry <= 0 {
		apierr.Write(w, apierr.BadRequest, `body: {"entry": an earn entry id, "reason", "actor", "ref"}`)
		return
	}
	es, dup, err := s.led().ReverseEarn(store.CreditReversal{Entry: in.Entry, Ref: in.Ref, Reason: in.Reason, Actor: in.Actor}, time.Now())
	if err != nil {
		creditsFail(w, err)
		return
	}
	s.creditsNudge()
	writeJSON(w, 200, map[string]any{"entries": es, "duplicate": dup})
}

func (s *Server) adminCreditFreeze(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Owner  int64  `json:"owner"`
		Node   string `json:"node"`
		Reason string `json:"reason"`
		Actor  string `json:"actor"`
		Ref    string `json:"ref"`
	}
	if !decodeCredits(w, r, &in) || !checkFields(w, [2]string{"ref", in.Ref}, [2]string{"reason", in.Reason}, [2]string{"actor", in.Actor}) {
		return
	}
	if in.Owner <= 0 {
		apierr.Write(w, apierr.BadRequest, `body: {"owner", "node"?, "reason", "actor", "ref"}`)
		return
	}
	var nodeKey int64
	if in.Node != "" {
		id, owner, err := s.st.NodeKeyByName(in.Node)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && owner != in.Owner) {
			apierr.Write(w, apierr.NotFound, "owner "+strconv.FormatInt(in.Owner, 10)+" has no node "+trunc(in.Node, 64))
			return
		}
		if err != nil {
			creditsFail(w, err)
			return
		}
		nodeKey = id
	}
	f, dup, err := s.led().FreezeCredits(store.CreditFreeze{Owner: in.Owner, NodeKey: nodeKey, Ref: in.Ref, Reason: in.Reason, Actor: in.Actor}, time.Now())
	if err != nil {
		creditsFail(w, err)
		return
	}
	s.invalidateMarketCache() // a frozen node leaves the priced tier
	s.creditsNudge()
	writeJSON(w, 200, map[string]any{"freeze": f, "duplicate": dup})
}

func (s *Server) adminCreditLift(w http.ResponseWriter, r *http.Request, id int64) {
	var in struct {
		Actor string `json:"actor"`
	}
	if !decodeCredits(w, r, &in) || !checkFields(w, [2]string{"actor", in.Actor}) {
		return
	}
	f, err := s.led().LiftFreeze(id, in.Actor, time.Now())
	if err != nil {
		creditsFail(w, err)
		return
	}
	s.invalidateMarketCache()
	s.creditsNudge()
	writeJSON(w, 200, map[string]any{"freeze": f})
}

func (s *Server) adminCreditCanary(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Node      string  `json:"node"`
		Model     string  `json:"model"`
		OK        *bool   `json:"ok"`
		LatencyMS float64 `json:"latencyMs"`
		Reason    string  `json:"reason"`
		Ref       string  `json:"ref"`
	}
	if !decodeCredits(w, r, &in) || !checkFields(w, [2]string{"ref", in.Ref}, [2]string{"node", in.Node}, [2]string{"model", in.Model}) {
		return
	}
	if in.OK == nil || in.LatencyMS < 0 || len(in.Reason) > 200 {
		apierr.Write(w, apierr.BadRequest, `body: {"node", "model", "ok": true|false, "latencyMs": 0 or more, "reason"?, "ref"}`)
		return
	}
	id, _, err := s.st.NodeKeyByName(in.Node)
	if errors.Is(err, sql.ErrNoRows) {
		apierr.Write(w, apierr.NotFound, "no node "+trunc(in.Node, 64))
		return
	}
	if err != nil {
		creditsFail(w, err)
		return
	}
	row, dup, err := s.led().RecordCanary(store.CanaryResult{NodeKey: id, Model: in.Model, OK: *in.OK, LatencyMS: in.LatencyMS, Reason: in.Reason,
		Ref: in.Ref, Actor: "canary"}, time.Now())
	if err != nil {
		creditsFail(w, err)
		return
	}
	var freeze any
	if row.Freeze != 0 {
		freeze = row.Freeze
		s.invalidateMarketCache()
	}
	s.creditsNudge()
	writeJSON(w, 200, map[string]any{"result": row, "freeze": freeze, "duplicate": dup})
}
