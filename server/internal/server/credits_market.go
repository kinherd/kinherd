// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/clientip"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/jsonobj"
	"kinherd.dev/hub/server/internal/nodes"
	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/sealing"
)

// The sealed-only market with fixed prices (docs/CREDITS.md, "Routing"): own devices first, then devices shared
// in trusted groups, both free, then other owners' priced listings on this hub, with a hold reserved atomically
// with dispatch.

// creditsMode reports whether the market runs on the pushed price table (market.enabled and market.priceTable).
func (s *Server) creditsMode() bool { return s.cfg.Market.Enabled && s.cfg.Market.PriceTable }

// Tiers of an offer in credits mode, in routing order. Tiers are never interleaved.
const (
	tierOwn    = 1 // the buyer's own devices: free
	tierShared = 2 // devices shared with the buyer in a trusted group: free
	tierPriced = 3 // other owners' market listings with a table price: priced
)

// creditOffers is offers() in credits mode: tier 1, then tier 2, then tier 3, each in the buyer's preference
// order. A tier-3 offer's quote is the table price at size S (a run prices its own size class). The per-node
// in-flight cap is applied where a node is handed out (GET /v1/sealing/keys) and taken (runPriced), so a request
// addressed to a busy node is told to retry instead of that its key is unknown.
func (s *Server) creditOffers(b buyer, id string, cands []nodes.Candidate) ([]offer, *apierr.Code, string) {
	ls, err := s.st.ListingsForModel(id)
	if err != nil {
		c := apierr.Unavailable
		return nil, &c, "could not read the listings; try again"
	}
	byNode := map[string]*store.Listing{}
	for i := range ls {
		byNode[ls[i].Node] = &ls[i]
	}
	now := time.Now()
	table, hasTable := s.priceTable(now)
	sPrice, priced := credits.Micro(0), false
	if hasTable {
		sPrice, priced = table.Price(id, credits.SizeS)
	}
	// Only a client key with reach "market" buys: the admin key and operator keys never pay other owners' devices.
	cross := s.crossOwner(b.p) && b.p.Kind == store.KindClient
	pol := s.earnPolicy()
	var tiers [4][]offer
	for _, c := range cands {
		o := offer{node: c.Name, seller: s.ownerOfKey(c.KeyID), keyID: c.KeyID, rank: c.Rank, modelInfo: c.Model, lan: c.LAN, sealAlias: c.SealAlias}
		o.latency, _ = s.latencyOf(id, c.LatencyMS, c.Device)
		if l := byNode[c.Name]; l != nil && l.Owner == o.seller { // a listing left over from a previous owner is void
			o.listing = l
		}
		if o.listing != nil && !o.listing.Enabled {
			continue
		}
		if o.seller < 0 { // the owner could not be read: never offered
			continue
		}
		if o.seller == b.p.Owner {
			o.own, o.named, o.tier = true, true, tierOwn
			tiers[tierOwn] = append(tiers[tierOwn], o)
			continue
		}
		if !s.shareable(c.Model) || !s.revocationReady(c) { // market.go: a chat model no signed package backs stays with its owner
			continue
		}
		if b.p.Shared && c.Protected && s.groupsEnabled() {
			if ok, err := s.st.SharedWith(b.p.Owner, c.KeyID, id); err == nil && ok {
				o.own, o.shared, o.named, o.tier = true, true, true, tierShared
				tiers[tierShared] = append(tiers[tierShared], o)
				continue
			}
		}
		o.named = s.knowsDevice(b.p.Owner, c.KeyID)
		if !cross || !priced || o.listing == nil || o.listing.Visibility != store.VisibilityMarket || !c.Protected {
			continue
		}
		if s.cfg.Market.RequireSealAlias && !c.SealAlias { // alias.go: it could only be named by its real name
			continue
		}
		if !s.perBuyerOffer(&o, b, c) { // alias.go: market.requirePerBuyerKeys
			continue
		}
		if !s.mayEarn(o.seller, b.p.Owner, c.KeyID, sPrice, pol, now) {
			continue
		}
		if s.sameNetwork(b.ip, c.Name) { // it would earn nothing (same_network): not offered, so it never works for free
			continue
		}
		o.tier, o.quote = tierPriced, sPrice
		tiers[tierPriced] = append(tiers[tierPriced], o)
	}
	if len(tiers[tierOwn])+len(tiers[tierShared])+len(tiers[tierPriced]) == 0 {
		c := apierr.ModelNotFound
		return nil, &c, fmt.Sprintf("no model %q available to this token", id)
	}
	if b.maxPrice != nil {
		var keep []offer
		for _, o := range tiers[tierPriced] {
			if o.quote <= *b.maxPrice {
				keep = append(keep, o)
			}
		}
		if len(keep) == 0 && len(tiers[tierOwn])+len(tiers[tierShared]) == 0 {
			c := apierr.MaxPriceExceeded
			return nil, &c, fmt.Sprintf("every shared device of %s costs more than maxPrice %s per request (cheapest %s)", id, *b.maxPrice,
				cheapest(tiers[tierPriced]))
		}
		tiers[tierPriced] = keep
	}
	var out []offer
	for t := tierOwn; t <= tierPriced; t++ {
		out = append(out, orderOffers(b.pref, tiers[t])...)
	}
	return out, nil, ""
}

// mayEarn reports whether a seller's node may take one more priced request from buyer: not frozen and under the
// earn caps. A ledger error leaves the node out.
func (s *Server) mayEarn(seller, buyer, nodeKey int64, amount credits.Micro, pol credits.EarnPolicy, now time.Time) bool {
	frozen, err := s.led().Frozen(seller, nodeKey)
	if err != nil || frozen {
		return false
	}
	ok, _, err := s.led().CanEarn(seller, buyer, nodeKey, amount, pol, now)
	return err == nil && ok
}

// inFlightRoom reports whether node serves fewer than market.nodeInFlight other owners' credit requests now.
func (s *Server) inFlightRoom(node string) bool {
	limit := s.cfg.Market.NodeInFlight
	if limit <= 0 {
		return true
	}
	s.mcache.mu.Lock()
	defer s.mcache.mu.Unlock()
	return s.mcache.inFlight[node] < limit
}

// acquireInFlight takes one of node's market.nodeInFlight slots; false when they are all taken. The caller
// releases it with releaseInFlight.
func (s *Server) acquireInFlight(node string) bool {
	limit := s.cfg.Market.NodeInFlight
	s.mcache.mu.Lock()
	defer s.mcache.mu.Unlock()
	if limit > 0 && s.mcache.inFlight[node] >= limit {
		return false
	}
	if s.mcache.inFlight == nil {
		s.mcache.inFlight = map[string]int{}
	}
	s.mcache.inFlight[node]++
	return true
}

func (s *Server) releaseInFlight(node string) {
	s.mcache.mu.Lock()
	defer s.mcache.mu.Unlock()
	if s.mcache.inFlight[node] <= 1 {
		delete(s.mcache.inFlight, node)
		return
	}
	s.mcache.inFlight[node]--
}

// creditPriceJSON is the "price" object of a run answer or route candidate in credits mode.
func creditPriceJSON(o offer, class credits.SizeClass, version string) map[string]any {
	switch {
	case o.shared:
		return map[string]any{"shared": true, "credits": credits.Micro(0)}
	case o.own:
		return map[string]any{"own": true, "credits": credits.Micro(0)}
	}
	m := map[string]any{"credits": o.quote, "listing": o.listingID()}
	if class != "" {
		m["sizeClass"] = class
	}
	if version != "" {
		m["priceVersion"] = version
	}
	return m
}

// insufficientMsg is the 402 insufficient_credits message of docs/CREDITS.md, "Routing".
func insufficientMsg(model string, price credits.Micro, class credits.SizeClass, avail credits.Micro) string {
	return fmt.Sprintf("%s costs %s credits per request (size %s) on the cheapest shared device and you have %s available; your own devices run %s for free",
		model, price, class, avail, model)
}

// routeCredits is routeMarket in credits mode. Plaintext requests only use the free tiers (another owner's device
// never sees a payload); a sealed request runs on the node it is addressed to, and when that node is priced the
// table price of the envelope's size class is reserved before the request is forwarded and settled on its answer.
func (s *Server) routeCredits(ctx context.Context, ri *reqInfo, id, ct string, body []byte) (routed, *apierr.Code, string, int) {
	b := s.buyerOf(ri)
	os, code, msg := s.offers(b, id, s.nodes.Candidates(id))
	if code != nil {
		return routed{}, code, msg, 0
	}
	s.noteShown(ri, os) // alias.go: answers name other accounts' devices by their alias
	local := b.p.Local
	if local { // local only (local.go): the client and the node must both be on the LAN
		if os, code, msg = localRelayOffers(ri, id, os); code != nil {
			return routed{}, code, msg, 0
		}
	}
	if ri.sealedTo == "" {
		var free []offer
		for _, o := range os {
			if o.tier != tierPriced {
				free = append(free, o)
			}
		}
		if len(free) == 0 {
			c := apierr.SealingRequired
			return routed{}, &c, "other accounts' devices take sealed requests only: " + sealingPointer, 0
		}
		return s.runFree(ctx, ri, b, id, ct, body, free, local)
	}
	var target *offer
	for i := range os {
		if os[i].node == ri.sealedTo {
			target = &os[i]
		}
	}
	if target == nil { // the offers changed since sealedTarget (a freeze, a cap, the local link)
		c := apierr.JobKeyUnknown
		return routed{}, &c, fmt.Sprintf("node %s is not available to this key for model %s now; fetch GET /v1/sealing/keys?model=%s again", ri.shownNode(ri.sealedTo), id, id), 0
	}
	if target.tier != tierPriced {
		return s.runFree(ctx, ri, b, id, ct, body, []offer{*target}, local)
	}
	return s.runPriced(ctx, ri, b, id, ct, body, *target, local)
}

// localSelector keeps the nodes of names a local-only key may use (the link is checked again under the lock).
func localSelector(names []string, local bool) nodes.Selector {
	return func(cs []nodes.Candidate) []string {
		if !local {
			return names
		}
		lan := map[string]bool{}
		for _, c := range cs {
			lan[c.Name] = c.LAN
		}
		var keep []string
		for _, n := range names {
			if lan[n] {
				keep = append(keep, n)
			}
		}
		return keep
	}
}

// runFree runs on the free tiers (own and group-shared devices): no hold, nothing charged.
func (s *Server) runFree(ctx context.Context, ri *reqInfo, b buyer, id, ct string, body []byte, os []offer, local bool) (routed, *apierr.Code, string, int) {
	names := make([]string, len(os))
	byNode := map[string]*offer{}
	for i := range os {
		names[i] = os[i].node
		byNode[os[i].node] = &os[i]
	}
	out, res, code, msg, retry := s.runOn(ctx, ri, id, ct, body, localSelector(names, local))
	served := byNode[res.Node]
	nodeOwner := int64(-1)
	if served != nil {
		nodeOwner = served.seller
	}
	if code == nil {
		s.countUsage(b.p, nodeOwner, ri, res, &out)
	} else if res.Node != "" {
		s.countPartialUsage(b.p, nodeOwner, ri, res)
	}
	if code == nil {
		if served != nil {
			out.obj.Set("price", creditPriceJSON(*served, "", ""))
		}
		out.obj.Set("charged", credits.Micro(0))
	}
	return out, code, msg, retry
}

// runPriced runs a sealed request on another owner's priced node: the hold is reserved before the request is
// forwarded (in the same transaction as the budget checks), settled when the node answered 2xx with a sealed
// answer, and released otherwise.
func (s *Server) runPriced(ctx context.Context, ri *reqInfo, b buyer, id, ct string, body []byte, o offer, local bool) (routed, *apierr.Code, string, int) {
	now := time.Now()
	fail := func(c apierr.Code, m string, retry int) (routed, *apierr.Code, string, int) {
		return routed{}, &c, m, retry
	}
	shown := s.shownName(o) // alias.go: never the seller's device name

	class := credits.ClassOf(len(body))
	table, ok := s.priceTable(now)
	price, priced := table.Price(id, class)
	if !ok || !priced {
		return fail(apierr.ModelNotFound, fmt.Sprintf("model %s has no price in this hub's price table", id), 0)
	}
	if b.maxPrice != nil && price > *b.maxPrice {
		return fail(apierr.MaxPriceExceeded, fmt.Sprintf("%s costs %s credits per request (size %s) on node %s, more than maxPrice %s", id, price, class, shown, *b.maxPrice), 0)
	}
	o.quote = price
	if s.sameNetwork(ri.ip, o.node) {
		return fail(apierr.JobKeyUnknown, fmt.Sprintf("node %s is on your network and is not offered to this key; fetch GET /v1/sealing/keys?model=%s again", shown, id), 0)
	}
	if _, _, _, code, msg, retry := s.withinBudget(b, []offer{o}); code != nil { // budget.go
		return routed{}, code, msg, retry
	}
	base := fmt.Sprintf("r:%d:%s", b.p.KeyID, ri.id)
	if h, err := s.st.LatestHold(base); err == nil && h.State != store.HoldRefunded {
		return fail(apierr.DuplicateRequest, "a request with this X-Request-ID was already charged or is still running; send a new X-Request-ID", 0)
	}
	ref := base
	if n, _ := s.st.CountHolds(base); n > 0 {
		ref = fmt.Sprintf("%s#%d", base, n+1)
	}
	if !s.acquireInFlight(o.node) {
		return fail(apierr.Busy, fmt.Sprintf("node %s is serving as many requests of other accounts as it takes; try again", shown), 1)
	}
	defer s.releaseInFlight(o.node)
	// No key name on a credit hold (docs/CREDITS.md: the ledger never records key names); the earn policy checks
	// the seller's freeze and caps for this size class, with its other running holds, before the request runs.
	pol := s.earnPolicy()
	_, err := s.led().Reserve(store.HoldRequest{Ref: ref, BaseRef: base, Buyer: b.p.Owner, KeyID: b.p.KeyID, Model: id,
		Source: store.HoldRelay, Amount: price, FeeBps: s.feeBps(), Seller: o.seller, Node: o.node, Listing: o.listing.ID,
		SizeClass: class, PriceVersion: table.Version, NodeKey: o.keyID, EarnPolicy: &pol,
		ExpiresAt: now.Add(time.Duration(s.cfg.Timeouts.RequestSec)*time.Second + time.Hour)})
	switch {
	case errors.Is(err, store.ErrBudgetExceeded):
		var be *store.BudgetError
		if errors.As(err, &be) {
			s.budgetReached(b.p.Owner, be.Scope, be.ID, be.Limit, &be.ResetAt)
		}
		c := apierr.BudgetExceeded
		return routed{}, &c, err.Error(), s.budgetRetry(b.p, &c)
	case errors.Is(err, store.ErrInsufficient):
		avail, _ := s.st.Balance(b.p.Owner)
		return fail(apierr.InsufficientCredits, insufficientMsg(id, price, class, avail), 0)
	case errors.Is(err, store.ErrDuplicate):
		return fail(apierr.DuplicateRequest, "a request with this X-Request-ID is already running", 0)
	case errors.Is(err, store.ErrEarnCap), errors.Is(err, store.ErrEarnFrozen):
		return fail(apierr.JobKeyUnknown, fmt.Sprintf("node %s takes no more requests of this size from your account now (%v); you were not charged, fetch GET /v1/sealing/keys?model=%s again", shown, err, id), 0)
	case err != nil:
		slog.Error("reserving credits failed", "err", err)
		return fail(apierr.Unavailable, "could not reserve credits; try again", 0)
	}
	out, res, code, msg, retry := s.runOn(ctx, ri, id, ct, body, localSelector([]string{o.node}, local))
	if code == nil {
		s.countUsage(b.p, o.seller, ri, res, &out)
	} else if res.Node != "" {
		s.countPartialUsage(b.p, o.seller, ri, res)
	}
	served := code == nil && res.Node == o.node && out.status == 200 && sealedAnswer(out.obj)
	charged, ok := s.settlePriced(ref, id, o, served, ri.ip)
	s.creditsNudge()
	if !ok {
		return fail(apierr.Unavailable, "could not settle credits for this request; you were not charged, try again", 0)
	}
	if code == nil {
		out.obj.Set("price", creditPriceJSON(o, class, table.Version))
		out.obj.Set("charged", charged)
	}
	return out, code, msg, retry
}

// settlePriced settles (served) or releases a priced hold and returns what the buyer was charged. false when the
// ledger could not settle it: the hold is then given back so nothing is charged for an answer that is withheld.
func (s *Server) settlePriced(ref, model string, o offer, served bool, clientIP string) (credits.Micro, bool) {
	now := time.Now()
	if !served {
		if _, err := s.led().ReleaseHold(ref, credits.ReleaseNotServed, now); err != nil && !errors.Is(err, store.ErrNotHeld) {
			slog.Error("releasing a credit hold failed", "ref", ref, "err", err)
			s.refundFallback(ref)
		}
		return 0, true
	}
	since := now // unknown: the young-account window (the longer one)
	if ow, err := s.st.Owner(o.seller); err == nil {
		since = ow.CreatedAt
	}
	res, err := s.led().SettleHold(ref, store.CreditSettlement{Seller: o.seller, NodeKey: o.keyID, Node: o.node, Listing: o.listing.ID,
		Price: o.quote, SameNetwork: s.sameNetwork(clientIP, o.node), SellerSince: since}, s.earnPolicy(), now)
	switch {
	case errors.Is(err, store.ErrNotHeld): // settled or released elsewhere (the expiry sweep): nothing more to charge
		return 0, true
	case err != nil:
		slog.Error("settling a credit hold failed", "ref", ref, "err", err)
		if _, err := s.led().ReleaseHold(ref, credits.ReleaseNotServed, now); err != nil && !errors.Is(err, store.ErrNotHeld) {
			s.refundFallback(ref)
		}
		return 0, false
	}
	if !res.Settled {
		if res.Reason != "" {
			s.metrics.Released(res.Reason)
			slog.Warn("a served priced request was released at settlement", "reason", res.Reason, "node", o.node, "model", model)
		}
		return 0, true
	}
	s.metrics.Charged(model, res.Price)
	return res.Price, true
}

// refundFallback gives a hold back through the market's refund when the credits ledger cannot release it.
func (s *Server) refundFallback(ref string) {
	if _, err := s.st.Refund(ref, credits.ReleaseNotServed); err != nil && !errors.Is(err, store.ErrNotHeld) {
		slog.Error("refunding a credit hold failed", "ref", ref, "err", err)
	}
}

// sealedAnswer reports whether a node's 200 answer carries a sealed response envelope (checked without opening
// it): the hub settles a priced request only for an answer the buyer can open.
func sealedAnswer(o *jsonobj.Object) bool {
	if o == nil {
		return false
	}
	var b64 string
	if !o.Get("sealed", &b64) || b64 == "" {
		return false
	}
	env, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return false
	}
	h, err := sealing.ParseHeader(env)
	return err == nil && h.Kind == sealing.KindResponse
}

// sameNetwork reports whether the buyer's client address and the node's connection address are in the same /24
// (IPv4) or /48 (IPv6): such a request earns nothing (credits.ReleaseSameNetwork). false when either is unknown.
// sameNetwork reports whether the client and the node connect from one network (/24 or /48): such a pair earns
// nothing, so a priced device on the buyer's network is neither offered nor run.
func (s *Server) sameNetwork(clientIP, node string) bool {
	if s.sameNetHook != nil {
		return s.sameNetHook(clientIP, node)
	}
	return s.realSameNetwork(clientIP, node)
}

func (s *Server) realSameNetwork(clientIP, node string) bool {
	c := clientip.Truncate(clientIP)
	if c == "" {
		return false
	}
	for _, n := range s.nodes.Snapshot() {
		if n.Name == node {
			return clientip.Truncate(n.RemoteIP) == c
		}
	}
	return false
}

// creditSealingKeys is GET /v1/sealing/keys in credits mode: the job keys in tier order, each with its "price"
// ({"own": true}, {"shared": true} or {"credits": {"S", "M", "L"}}). Priced devices the available balance cannot
// cover at size S, and devices at their in-flight cap, are left out; 402 insufficient_credits when that leaves
// nothing and no free device serves the model.
func (s *Server) creditSealingKeys(ctx context.Context, w http.ResponseWriter, ri *reqInfo, id string) {
	b := s.buyerOf(ri)
	os, code, _ := s.offers(b, id, s.nodes.Candidates(id))
	if code != nil {
		os = nil
	}
	var avail credits.Micro
	for _, o := range os {
		if o.tier == tierPriced {
			bal, err := s.st.Balance(b.p.Owner)
			if err != nil {
				apierr.Write(w, apierr.Unavailable, "could not read the balance; try again")
				return
			}
			avail = bal
			break
		}
	}
	t, _ := s.priceTable(time.Now())
	prices := t.PricesOf()[id]
	keys := []map[string]any{}
	free, pricedSeen := 0, false
	var cheapestS credits.Micro
	jks := s.offerJobKeys(ctx, os) // sealed.go: per-buyer bundles where they apply
	for i, o := range os {
		jk := jks[i]
		if jk == nil {
			continue
		}
		var price map[string]any
		switch o.tier {
		case tierOwn:
			price, free = map[string]any{"own": true}, free+1
		case tierShared:
			price, free = map[string]any{"shared": true}, free+1
		default:
			if !pricedSeen || o.quote < cheapestS {
				cheapestS = o.quote
			}
			pricedSeen = true
			if o.quote > avail || !s.inFlightRoom(o.node) {
				continue
			}
			price = map[string]any{"credits": prices}
		}
		fp := jk.Fingerprint()
		keys = append(keys, map[string]any{"node": s.bindingName(o), "jobKey": jk, "fingerprint": fp, "short": sealing.Short(fp), "price": price}) // alias.go
	}
	if len(keys) == 0 && free == 0 && pricedSeen && cheapestS > avail {
		apierr.Write(w, apierr.InsufficientCredits, insufficientMsg(id, cheapestS, credits.SizeS, avail))
		return
	}
	writeJSON(w, 200, map[string]any{"model": id, "keys": keys})
}
