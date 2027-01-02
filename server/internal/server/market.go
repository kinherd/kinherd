// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/devclass"
	"kinherd.dev/hub/server/internal/market"
	"kinherd.dev/hub/server/internal/nodes"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/ticket"
)

// The credits marketplace: which listings a buyer may use and at what price, reserving and
// settling credits around relayed runs, and the owner-scoped API.

// ScopeListingsWrite lets a client key change its owner's listings.
const ScopeListingsWrite = "listings:write"

const metaFeeBps = "market.feeBps"

// feeBps is the platform fee in basis points: the admin's runtime setting, else the config.
func (s *Server) feeBps() int64 {
	if v, err := strconv.ParseInt(s.st.Meta(metaFeeBps), 10, 64); err == nil && v >= 0 && v <= 10000 {
		return v
	}
	return int64(math.Round(s.cfg.Market.FeePercent * 100))
}

// marketEnabled reports whether the cross-owner marketplace is on (market.enabled / AIGW_MARKETPLACE).
func (s *Server) marketEnabled() bool { return s.cfg.Market.Enabled }

// marketDisabled answers a market-only endpoint while the marketplace is off; true when it did.
func (s *Server) marketDisabled(w http.ResponseWriter) bool {
	if s.marketEnabled() {
		return false
	}
	apierr.Write(w, apierr.MarketDisabled, "the marketplace is off on this hub (market.enabled / AIGW_MARKETPLACE); requests only run on your own nodes")
	return true
}

// setListing puts the number of o's listing in price. It is the same for every buyer, so one who has a name of his own
// for the device does not get it (alias.go).
func (o offer) setListing(price map[string]any) {
	switch {
	case o.pseudo != "":
	case o.listing == nil:
		price["listing"] = nil
	default:
		price["listing"] = o.listing.ID
	}
}

// priceJSON is the "price" object of a route candidate or run answer.
func (o offer) priceJSON() map[string]any {
	m := map[string]any{"credits": o.quote}
	o.setListing(m)
	if o.own {
		m["own"] = true
	} else if o.listing != nil && o.listing.PerSecond > 0 {
		m["perRequest"], m["perSecond"] = o.listing.Price, o.listing.PerSecond
	}
	return m
}

// quoteOf is what one request on l costs at most: the per-request price plus the per-second price for twice the
// expected latency (capped at the request timeout). Capture never exceeds it.
func (s *Server) quoteOf(l store.Listing, latencyMS float64) credits.Micro {
	q := l.Price
	if l.PerSecond > 0 {
		if latencyMS <= 0 {
			latencyMS = devclass.DefaultLatencyMS
		}
		sec := math.Min(2*latencyMS/1000, float64(s.cfg.Timeouts.RequestSec))
		q += credits.Micro(math.Ceil(sec * float64(l.PerSecond)))
	}
	return q
}

// chargeOf is what a served request costs: price + per-second × the node's time, at most the quote.
func chargeOf(base, perSec credits.Micro, d time.Duration, quote credits.Micro) credits.Micro {
	c := base + credits.Micro(math.Ceil(d.Seconds()*float64(perSec)))
	return min(c, quote)
}

func cheapest(os []offer) credits.Micro {
	c := os[0].quote
	for _, o := range os {
		c = min(c, o.quote)
	}
	return c
}

// affordable drops priced offers the buyer's available balance cannot cover; insufficient_credits when nothing
// is left.
func (s *Server) affordable(b buyer, os []offer) ([]offer, *apierr.Failure) {
	if !anyPriced(os) {
		return os, nil
	}
	bal, err := s.st.Balance(b.p.Owner)
	if err != nil {
		return nil, apierr.Fail(apierr.Unavailable, "could not read the wallet; try again")
	}
	out := upTo(os, bal)
	if len(out) == 0 {
		return nil, apierr.Fail(apierr.InsufficientCredits, "this request costs %s credits; the wallet has %s available", cheapest(os), bal)
	}
	return out, nil
}

func anyPriced(os []offer) bool {
	return slices.ContainsFunc(os, func(o offer) bool { return o.quote > 0 })
}

// upTo keeps the offers that cost at most limit.
func upTo(os []offer, limit credits.Micro) (out []offer) {
	for _, o := range os {
		if o.quote <= limit {
			out = append(out, o)
		}
	}
	return out
}

// holdRef is the hold's ref for this request: the key and the request id, so a retry of a request that was served
// (or is still running) is refused instead of charged twice, and a retry after a failure (refunded) runs as a new
// attempt. Of two requests with one id at the same moment both may get the same ref here; the ref is unique, so only one
// of them can reserve it (reserveFailure answers the other).
func (s *Server) holdRef(b buyer, ri *reqInfo) (ref, base string, f *apierr.Failure) {
	base = fmt.Sprintf("r:%d:%s", b.p.KeyID, ri.id)
	n, live, err := s.st.Attempts(base)
	if err != nil {
		slog.Error("reading the holds of a request id failed", "err", err)
		return "", "", apierr.Fail(apierr.Unavailable, "could not check this X-Request-ID; try again")
	}
	if live {
		return "", "", apierr.Fail(apierr.DuplicateRequest, "a request with this X-Request-ID was already charged or is still running; send a new X-Request-ID")
	}
	if n > 0 {
		return fmt.Sprintf("%s#%d", base, n+1), base, nil
	}
	return base, base, nil
}

// reserveFailure explains a refused reservation (nil when it was made); insufficient is the 402 message.
func (s *Server) reserveFailure(b buyer, err error, insufficient func() string) *apierr.Failure {
	var be *store.BudgetError
	switch {
	case err == nil:
		return nil
	case errors.Is(err, store.ErrBudgetExceeded): // budget.go: a key's or team's spend cap
		if errors.As(err, &be) {
			s.budgetReached(b.p.Owner, be.Scope, be.ID, be.Limit, &be.ResetAt)
		}
		return apierr.Fail(apierr.BudgetExceeded, "%s", err).Retry(s.budgetRetry(b.p))
	case errors.Is(err, store.ErrInsufficient):
		return apierr.Fail(apierr.InsufficientCredits, "%s", insufficient())
	case errors.Is(err, store.ErrDuplicate):
		return apierr.Fail(apierr.DuplicateRequest, "a request with this X-Request-ID is already running")
	}
	slog.Error("reserving credits failed", "err", err)
	return apierr.Fail(apierr.Unavailable, "could not reserve credits; try again")
}

// relayHold reserves the most any eligible offer can cost before a relayed run. It returns "" when nothing is
// priced.
func (s *Server) relayHold(b buyer, ri *reqInfo, id string, os []offer) (string, *apierr.Failure) {
	var amount credits.Micro
	for _, o := range os {
		amount = max(amount, o.quote)
	}
	if amount == 0 {
		return "", nil
	}
	ref, base, f := s.holdRef(b, ri)
	if f != nil {
		return "", f
	}
	_, err := s.st.Reserve(store.HoldRequest{Ref: ref, BaseRef: base, Buyer: b.p.Owner, KeyID: b.p.KeyID, KeyName: b.p.Name, Model: id,
		Source: store.HoldRelay, Amount: amount, FeeBps: s.feeBps(),
		ExpiresAt: time.Now().Add(time.Duration(s.cfg.Timeouts.RequestSec)*time.Second + time.Hour)})
	return ref, s.reserveFailure(b, err, func() string {
		return fmt.Sprintf("this request reserves up to %s credits; the wallet does not cover it", amount)
	})
}

// settleRelay captures the served offer's price (or refunds on failure) and returns what was charged.
func (s *Server) settleRelay(ref string, served *offer, ok bool, d time.Duration) credits.Micro {
	if ref == "" {
		return 0
	}
	if !ok || served == nil || served.own || served.listing == nil {
		if _, err := s.st.Refund(ref, "not served"); err != nil && !errors.Is(err, store.ErrNotHeld) {
			slog.Error("refund failed", "ref", ref, "err", err)
		}
		return 0
	}
	l := served.listing
	h, err := s.st.Capture(ref, store.Settlement{Seller: served.seller, Node: served.node, Listing: l.ID, BasePrice: l.Price, PerSec: l.PerSecond,
		Amount: chargeOf(l.Price, l.PerSecond, d, served.quote)})
	if err != nil {
		slog.Error("capture failed", "ref", ref, "err", err)
		return 0
	}
	s.metrics.Charged(h.Model, h.Captured)
	return h.Captured
}

// expireHolds refunds what is held for runs that ended with the last hub process, at start, and holds nobody settled (the
// unused rest of direct tickets at expiry + holdGraceSeconds) at start and then periodically (every 30 s, or a quarter of
// the grace when shorter).
func (s *Server) expireHolds(ctx context.Context) {
	every := min(30*time.Second, max(s.holdGrace()/4, time.Second))
	t := time.NewTicker(every)
	defer t.Stop()
	for lost := true; ; {
		lost = lost && !s.releaseLostHolds()
		s.sweepHolds(time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// releaseLostHolds refunds the relayed runs from before this hub started; false when some may be left.
func (s *Server) releaseLostHolds() bool {
	n, err := s.st.ReleaseLostHolds(s.started)
	if n > 0 {
		slog.Info("credits of interrupted requests given back", "holds", n)
		s.creditsNudge()
	}
	if err != nil {
		slog.Error("giving back the credits of interrupted requests failed", "err", err)
	}
	return err == nil && n == 0
}

// sweepHolds refunds the holds expired at now, including direct holds older than a ticket's lifetime + the grace
// (holds reserved under an older, longer grace). It returns how many.
func (s *Server) sweepHolds(now time.Time) int {
	n, err := s.st.ExpireHolds(now, now.Add(-ticket.Lifetime-s.holdGrace()))
	if err != nil {
		slog.Error("expiring holds failed", "err", err)
	} else if n > 0 {
		slog.Info("expired holds refunded", "holds", n)
		s.creditsNudge()
	}
	return n
}

// --- owner-scoped API ---

// listingRow is one node × model of an owner, with its listing (explicit or implicit) and the suggestion.
type listingRow struct {
	Node       string            `json:"node"`
	Model      string            `json:"model"`
	Version    string            `json:"version,omitempty"`
	Online     bool              `json:"online"`
	Class      string            `json:"class"`
	Listing    *store.Listing    `json:"listing"` // nil: not listed (private, free for the owner's keys)
	Price      credits.Micro     `json:"price"`
	PerSecond  credits.Micro     `json:"pricePerSecond"`
	Enabled    bool              `json:"enabled"`
	Visibility string            `json:"visibility"`
	Suggestion market.Suggestion `json:"suggestion"`
	NotOffered string            `json:"notOffered,omitempty"` // why other accounts cannot buy it, listed or not
	OwnerOnly  bool              `json:"ownerOnly,omitempty"`  // others never get it, in groups neither
}

// whyNotOffered says to its owner why model mo of node n is not for sale to accounts that do not know the device: its package,
// or that the device rests for everybody; "" when it is, and without credits.
func (s *Server) whyNotOffered(n nodes.Info, mo protocol.Model) string {
	if !s.creditsMode() {
		return ""
	}
	if why := s.notOffered(mo, n.Device.OS); why != "" && !s.undecided(mo) {
		return why
	}
	if now := time.Now(); n.KeyID != 0 {
		if r := s.mcache.rests.of(0, n.KeyID, now); r.why != restNot {
			return fmt.Sprintf("Others cannot use it for credits for another %s: this device did not answer requests of several accounts, or not in a readable way. This ends by itself.", r.minutes(now))
		}
	}
	return ""
}

// suggestion prices model on a node from what the hub knows. In credits mode it is the table's price, and LatencySource
// stays empty: that is how a client knows that a price it sends counts on this hub.
func (s *Server) suggestion(node, model, backend string, live float64, dev protocol.Device, market_ []store.Listing) market.Suggestion {
	if s.creditsMode() {
		t, _ := s.priceTable(time.Now())
		p, _ := t.Price(model, credits.SizeS)
		lo, hi := s.priceBounds(t, model)
		return market.Suggestion{Price: p, Low: p, High: p, Min: lo, Max: hi, Explanation: "the price list of this hub"}
	}
	lat, src := s.latencyOf(model, live, dev)
	var others []credits.Micro
	for _, l := range market_ {
		if l.Model == model && l.Node != node {
			others = append(others, l.Price)
		}
	}
	return market.Suggest(s.cfg.Market, market.Input{Model: model, LatencyMS: lat, LatencySource: src, Class: s.classOf(model, backend, dev),
		Others: others})
}

// classOf is the device class of model on a node: its live backend, else the registry result's for that device,
// else the device's accelerators (devclass.ClassOf).
func (s *Server) classOf(model, liveBackend string, dev protocol.Device) string {
	if c := devclass.BackendClass(liveBackend); c != "" {
		return c
	}
	_, reg := s.registryOf(model, dev)
	return devclass.ClassOf("", reg, dev.Accelerators)
}

func (s *Server) listingRows(owner int64) ([]listingRow, error) {
	own, err := s.st.ListingsForOwner(owner)
	if err != nil {
		return nil, err
	}
	mkt, err := s.st.MarketListings()
	if err != nil {
		return nil, err
	}
	explicit := map[string]*store.Listing{}
	for i := range own {
		explicit[own[i].Node+"\x00"+own[i].Model] = &own[i]
	}
	seen := map[string]bool{}
	var rows []listingRow
	for _, n := range s.nodes.Snapshot() {
		if n.Pending || s.ownerOfKey(n.KeyID) != owner {
			continue
		}
		for _, m := range n.Models {
			k := n.Name + "\x00" + m.ID
			seen[k] = true
			row := listingRow{Node: n.Name, Model: m.ID, Version: m.Version, Online: n.Online, Class: s.classOf(m.ID, m.Backend, n.Device),
				Listing: explicit[k], Enabled: true, Visibility: store.VisibilityPrivate,
				Suggestion: s.suggestion(n.Name, m.ID, m.Backend, n.LatencyMS[m.ID], n.Device, mkt), NotOffered: s.whyNotOffered(n, m), OwnerOnly: s.onlyForOwner(m)}
			rows = append(rows, row)
		}
	}
	for _, l := range own { // listings of nodes that are offline now
		if k := l.Node + "\x00" + l.Model; !seen[k] {
			rows = append(rows, listingRow{Node: l.Node, Model: l.Model, Class: devclass.ClassCPU, Listing: explicit[k],
				Suggestion: s.suggestion(l.Node, l.Model, "", 0, protocol.Device{}, mkt)})
		}
	}
	for i := range rows {
		if l := rows[i].Listing; l != nil {
			rows[i].Price, rows[i].PerSecond, rows[i].Enabled, rows[i].Visibility = l.Price, l.PerSecond, l.Enabled, l.Visibility
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Node != rows[j].Node {
			return rows[i].Node < rows[j].Node
		}
		return rows[i].Model < rows[j].Model
	})
	if rows == nil {
		rows = []listingRow{}
	}
	return rows, nil
}

// listingInput is one listing change.
type listingInput struct {
	Node       string         `json:"node"`
	Model      string         `json:"model"`
	Price      *credits.Micro `json:"price"`
	PerSecond  *credits.Micro `json:"pricePerSecond"`
	Enabled    *bool          `json:"enabled"`
	Visibility string         `json:"visibility"`
}

// applyListing validates and stores one listing change for principal p (admin: any node; node key: itself; client
// key with listings:write: its owner's nodes).
func (s *Server) applyListing(p *auth.Principal, in listingInput) (store.Listing, *apierr.Code, string) {
	bad := func(c apierr.Code, m string) (store.Listing, *apierr.Code, string) { return store.Listing{}, &c, m }
	if !nodes.ModelID.MatchString(in.Model) || in.Node == "" || len(in.Node) > 64 {
		return bad(apierr.BadRequest, "node and model are required")
	}
	owner, err := s.st.NodeOwner(in.Node)
	if err != nil || p.Kind != auth.KindAdmin && p.Owner != owner { // another account's device is not confirmed
		return bad(apierr.NotFound, "no node named "+trunc(in.Node, 64))
	}
	switch {
	case p.Kind == auth.KindAdmin:
	case p.Kind == store.KindNode && p.Name == in.Node && p.Owner == owner:
	case p.Kind == store.KindClient && owner == p.Owner && hasScope(p, ScopeListingsWrite):
	default:
		return bad(apierr.Forbidden, "only the admin, the node's own key or a client key of its owner with scope "+ScopeListingsWrite+" may change this listing")
	}
	t, _ := s.priceTable(time.Now()) // both read before the transaction
	ownerOnly := in.Visibility == store.VisibilityMarket && s.reportsOwnerOnly(in.Node, in.Model)
	l, err := s.st.ChangeListing(owner, in.Node, in.Model, func(l *store.Listing) error { return s.changeListing(t, ownerOnly, in, l) })
	var refused listingRefused
	switch {
	case errors.As(err, &refused):
		return bad(apierr.BadRequest, err.Error())
	case err != nil:
		slog.Error("storing a listing failed", "node", in.Node, "model", in.Model, "err", err)
		return bad(apierr.Unavailable, "could not store the listing; try again")
	}
	return l, nil, ""
}

// listingRefused is why a listing may not be changed as asked.
type listingRefused string

func (e listingRefused) Error() string { return string(e) }

// changeListing changes in cur what in names, and refuses what this hub does not allow. A model that is ownerOnly cannot
// go on the market; one that is there from before can still be paused and resumed: a pause stops it for its owner too.
func (s *Server) changeListing(t credits.PriceTable, ownerOnly bool, in listingInput, cur *store.Listing) error {
	was := *cur
	if in.Price != nil {
		cur.Price = *in.Price
	}
	if in.PerSecond != nil {
		cur.PerSecond = *in.PerSecond
	}
	if in.Enabled != nil {
		cur.Enabled = *in.Enabled
	}
	if in.Visibility != "" {
		cur.Visibility = in.Visibility
	}
	if cur.Visibility != store.VisibilityPrivate && cur.Visibility != store.VisibilityMarket {
		return listingRefused(`visibility: "private" or "market"`)
	}
	if ownerOnly && cur.Visibility == store.VisibilityMarket && was.Visibility != store.VisibilityMarket {
		return listingRefused(in.Model + ": " + onlyYou)
	}
	if s.creditsMode() { // the price of a small request (docs/CREDITS.md, "Who sets the price"); 0: the table's
		cur.PerSecond = 0
		suggested, priced := t.Price(in.Model, credits.SizeS)
		// One that lost its price while it was on the market is not offered; its owner can still pause and resume it.
		if in.Visibility == store.VisibilityMarket && !priced && (cur.Enabled || was.Visibility != store.VisibilityMarket) {
			return listingRefused(fmt.Sprintf("%s has no price in this hub's price table; it can only be shared for credits once it has one", in.Model))
		}
		// A price that stays as it is always passes: the bounds may have changed since, and its owner must still be able to
		// switch the device off. A number that comes back as it was, as the app before 0.3.8 sends it, is no new price.
		if (in.Price == nil || *in.Price == was.Price) && !offered(was) && offered(*cur) && s.leftover(t, *cur) {
			cur.Price = 0
		}
		if p := cur.Price; p != was.Price && p != 0 && p != suggested {
			if lo, hi := s.priceBounds(t, in.Model); p < lo || p > hi || !p.TwoDigits() {
				msg := fmt.Sprintf("price: %s to %s credits for a small request of %s, with at most two digits that count, such as 12 or 4.5", lo, hi, in.Model)
				if lo == hi {
					msg = fmt.Sprintf("price: this hub fixes a small request of %s at %s credits", in.Model, lo)
				}
				if priced {
					msg += fmt.Sprintf(" (suggested: %s)", suggested)
				}
				return listingRefused(msg)
			}
		}
		return nil
	}
	lo, hi := s.cfg.Market.Limits(in.Model)
	minP, maxP := credits.FromFloat(lo), credits.FromFloat(hi)
	if cur.Price > maxP || cur.PerSecond > maxP || cur.Price < 0 || cur.PerSecond < 0 {
		return listingRefused(fmt.Sprintf("price: at most %s credits per request (and per second) for %s", maxP, in.Model))
	}
	if cur.Visibility == store.VisibilityMarket && cur.Price < minP {
		return listingRefused(fmt.Sprintf("price: a market listing of %s costs at least %s credits per request", in.Model, minP))
	}
	return nil
}

func daysParam(r *http.Request) (int, time.Time) {
	days, _ := strconv.Atoi(r.URL.Query().Get("days"))
	if days <= 0 || days > 366 {
		days = 30
	}
	t, _ := time.Parse("2006-01-02", sinceDay(days))
	return days, t
}

// marketAPI serves GET|PUT /v1/listings, GET /v1/wallet, GET /v1/earnings and GET /v1/spend.
func (s *Server) marketAPI(w http.ResponseWriter, r *http.Request, p *auth.Principal, path string) {
	owner, ok := s.ownerScope(w, r, p)
	if !ok {
		return
	}
	if path == "/v1/earnings" && s.marketDisabled(w) { // sales to other owners only exist with the market on
		return
	}
	switch path {
	case "/v1/listings":
		switch r.Method {
		case http.MethodGet:
			rows, err := s.listingRows(owner)
			if err != nil {
				apierr.Write(w, apierr.Internal, "listings query failed")
				return
			}
			// With the market off the listings stay readable and editable, but none is offered to other owners.
			writeJSON(w, 200, map[string]any{"owner": owner, "listings": rows, "feePercent": float64(s.feeBps()) / 100,
				"marketEnabled": s.marketEnabled()})
		case http.MethodPut:
			body, ok := readBody(w, r, 256<<10, apierr.Write)
			if !ok {
				return
			}
			var batch struct {
				Listings []listingInput `json:"listings"`
			}
			if err := json.Unmarshal(body, &batch); err != nil || batch.Listings == nil {
				var one listingInput
				if err := json.Unmarshal(body, &one); err != nil {
					apierr.Write(w, apierr.BadRequest, `body: {"node","model","price","pricePerSecond"?,"enabled"?,"visibility"?} or {"listings":[…]}`)
					return
				}
				batch.Listings = []listingInput{one}
			}
			if len(batch.Listings) > 256 {
				apierr.Write(w, apierr.BadRequest, "at most 256 listings per request")
				return
			}
			out := []store.Listing{}
			for i, in := range batch.Listings {
				l, code, msg := s.applyListing(p, in)
				if code != nil {
					apierr.Write(w, *code, fmt.Sprintf("listings[%d]: %s", i, msg))
					return
				}
				out = append(out, l)
			}
			writeJSON(w, 200, map[string]any{"listings": out})
		default:
			notAllowed(w, "GET, PUT", false)
		}
		return
	}
	if r.Method != http.MethodGet {
		notAllowed(w, "GET", false)
		return
	}
	switch path {
	case "/v1/wallet":
		o, _ := s.st.Owner(owner)
		hist, err := s.st.WalletHistory(owner, 100)
		holds, err2 := s.st.OpenHolds(owner, 100)
		if err != nil || err2 != nil {
			apierr.Write(w, apierr.Internal, "wallet query failed")
			return
		}
		type holdJSON struct {
			Ref      string        `json:"ref"`
			Source   string        `json:"source"`
			Model    string        `json:"model"`
			Node     string        `json:"node,omitempty"`
			Key      string        `json:"key"`
			Held     credits.Micro `json:"held"`
			Uses     int           `json:"uses"`
			Used     int           `json:"used"`
			Expires  time.Time     `json:"expiresAt"`
			Captured credits.Micro `json:"captured"`
		}
		hj := []holdJSON{}
		for _, h := range holds {
			node := h.Node
			if h.Seller != owner && !s.knowsDevice(owner, h.NodeKey) { // another account's device: its alias, or nothing when its key is not recorded (alias.go)
				node = ""
				if h.NodeKey != 0 {
					node = s.aliasFor(owner, h.Node, h.NodeKey, s.perBuyerName(h.Node))
				}
			}
			hj = append(hj, holdJSON{Ref: h.Ref, Source: h.Source, Model: h.Model, Node: node, Key: h.KeyName, Held: h.Remaining(), Uses: h.Uses,
				Used: h.Consumed, Expires: h.ExpiresAt, Captured: h.Captured})
		}
		writeJSON(w, 200, map[string]any{"owner": map[string]any{"id": o.ID, "name": o.Name}, "balance": o.Balance, "held": o.Held,
			"holds": hj, "history": hist})
	case "/v1/earnings":
		days, since := daysParam(r)
		rows, err := s.st.Earnings(owner, since)
		if err != nil {
			apierr.Write(w, apierr.Internal, "earnings query failed")
			return
		}
		var req int64
		var gross, fee, net credits.Micro
		for _, x := range rows {
			req, gross, fee, net = req+x.Requests, gross+x.Gross, fee+x.Fee, net+x.Net
		}
		writeJSON(w, 200, map[string]any{"owner": owner, "days": days, "earnings": rows,
			"total": map[string]any{"requests": req, "gross": gross, "fee": fee, "net": net}})
	case "/v1/spend":
		days, since := daysParam(r)
		rows, err := s.st.Spend(owner, since)
		if err != nil {
			apierr.Write(w, apierr.Internal, "spend query failed")
			return
		}
		var req int64
		var spent credits.Micro
		for _, x := range rows {
			req, spent = req+x.Requests, spent+x.Spent
		}
		o, _ := s.st.Owner(owner)
		writeJSON(w, 200, map[string]any{"owner": owner, "days": days, "spend": rows, "total": map[string]any{"requests": req, "spent": spent},
			"held": o.Held})
	default:
		apierr.Write(w, apierr.NotFound, "unknown endpoint "+trunc(r.URL.Path, 80))
	}
}

// --- admin ---

func (s *Server) marketStatus() map[string]any {
	plat, _ := s.st.PlatformBalance()
	check := "ok"
	if err := s.st.LedgerCheck(); err != nil {
		check = err.Error()
	}
	return map[string]any{"enabled": s.marketEnabled(), "feePercent": float64(s.feeBps()) / 100, "platformBalance": plat, "ledger": check,
		"minPrice": credits.FromFloat(s.cfg.Market.MinPrice), "maxPrice": credits.FromFloat(s.cfg.Market.MaxPrice)}
}

// --- public ---

// marketRow is what the market offers of one model; prices are for a small request in credits mode.
type marketRow struct {
	Model       string         `json:"model"`
	Version     string         `json:"version"`
	Task        string         `json:"task"`
	Listings    int            `json:"listings"`
	MinPrice    credits.Micro  `json:"minPrice"`
	MedianPrice credits.Micro  `json:"medianPrice"`
	MaxPrice    credits.Micro  `json:"maxPrice"`
	DeviceClass map[string]int `json:"deviceClasses"`
	P50MSMin    *float64       `json:"p50msMin"`
	P50MSMax    *float64       `json:"p50msMax"`
}

// publicMarket is GET /public/v1/market: what the market offers, without node names, owners or addresses.
func (s *Server) publicMarket() any {
	return map[string]any{"models": s.marketRows(), "feePercent": float64(s.feeBps()) / 100, "currency": "credits"}
}

// forSale keeps the listings that another account can buy from in credits mode, each with what it asks for a small request.
// creditOffers says which: it is asked for a buyer who is nobody in particular, in no group and with any price.
func (s *Server) forSale(ls []store.Listing) []store.Listing {
	most := credits.Max
	nobody := buyer{p: &auth.Principal{Kind: store.KindClient, Reach: store.ReachMarket}, maxPrice: &most}
	refuse := s.refuseSealedChat()
	asks := map[string]map[int64]credits.Micro{} // model, listing
	var out []store.Listing
	for _, l := range ls {
		if asks[l.Model] == nil {
			asks[l.Model] = map[int64]credits.Micro{}
			os, _ := s.creditOffers(nobody, l.Model, s.nodes.Candidates(l.Model))
			for _, o := range os {
				if o.tier == tierPriced && s.takesSealed(o, refuse) {
					asks[l.Model][o.listing.ID] = o.quote
				}
			}
		}
		if ask, ok := asks[l.Model][l.ID]; ok {
			l.Price = ask
			out = append(out, l)
		}
	}
	return out
}

// marketRows are the models other accounts' devices serve on the market now, by name.
func (s *Server) marketRows() []marketRow {
	ls, _ := s.st.MarketListings()
	type agg struct {
		prices  []credits.Micro
		classes map[string]int
		lat     []float64
		version string
		task    string
	}
	byModel := map[string]*agg{}
	snap := map[string]nodes.Info{}
	for _, n := range s.nodes.Snapshot() {
		snap[n.Name] = n
	}
	if s.creditsMode() {
		ls = s.forSale(ls)
	}
	for _, l := range ls {
		n, ok := snap[l.Node]
		if !ok || !n.Online || n.Pending || n.Protections == nil || !n.Protections.Serving || s.ownerOfKey(n.KeyID) != l.Owner {
			continue
		}
		var mo *protocol.Model
		for i := range n.Models {
			if n.Models[i].ID == l.Model {
				mo = &n.Models[i]
			}
		}
		if mo == nil {
			continue
		}
		a := byModel[l.Model]
		if a == nil {
			a = &agg{classes: map[string]int{}, version: mo.Version, task: mo.Task}
			byModel[l.Model] = a
		}
		a.prices = append(a.prices, l.Price)
		a.classes[s.classOf(mo.ID, mo.Backend, n.Device)]++
		if lat, _ := s.latencyOf(l.Model, n.LatencyMS[l.Model], n.Device); lat > 0 {
			a.lat = append(a.lat, lat)
		}
	}
	out := []marketRow{}
	for id, a := range byModel {
		sort.Slice(a.prices, func(i, j int) bool { return a.prices[i] < a.prices[j] })
		r := marketRow{Model: id, Version: a.version, Task: a.task, Listings: len(a.prices), MinPrice: a.prices[0], MaxPrice: a.prices[len(a.prices)-1],
			MedianPrice: a.prices[len(a.prices)/2], DeviceClass: a.classes}
		if len(a.prices)%2 == 0 {
			r.MedianPrice = (a.prices[len(a.prices)/2-1] + a.prices[len(a.prices)/2]) / 2
		}
		if len(a.lat) > 0 {
			sort.Float64s(a.lat)
			lo, hi := math.Round(a.lat[0]*10)/10, math.Round(a.lat[len(a.lat)-1]*10)/10
			r.P50MSMin, r.P50MSMax = &lo, &hi
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Model < out[j].Model })
	return out
}
