// SPDX-License-Identifier: Apache-2.0

package server

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/clientip"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/jsonobj"
	"kinherd.dev/hub/server/internal/nodes"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/sealing"
)

// The sealed-only market with prices per request (docs/CREDITS.md, "Routing"): own devices first, then devices shared
// in trusted groups, both free, then other owners' priced listings on this hub, with a hold reserved atomically
// with dispatch.

// creditsMode reports whether the market runs on the pushed price table (market.enabled and market.priceTable).
func (s *Server) creditsMode() bool { return s.cfg.Market.Enabled && s.cfg.Market.PriceTable }

// Tiers of an offer in credits mode, in routing order. Tiers are never interleaved.
const (
	tierOwn    = 1 // the buyer's own devices: free
	tierShared = 2 // devices shared with the buyer in a trusted group: free
	tierPriced = 3 // other owners' market listings of a model the table has a price for: priced
)

// creditOffers is offers() in credits mode: tier 1, then tier 2, then tier 3, each in the buyer's preference
// order. A tier-3 offer's quote is its price for the request's size class; for a sealed run, at most what the key was
// told (shown.go). The per-node in-flight cap is applied where a node is handed out (GET /v1/sealing/keys) and taken
// (runPriced), so a request addressed to a busy node is told to retry instead of that its key is unknown. In the same
// way the buyer's limit (shown.go) leaves dearer devices out, and a rest (market_rest.go) the devices that rest for the
// buyer, except for a sealed run, which runPriced refuses with the reason.
func (s *Server) creditOffers(b buyer, id string, cands []nodes.Candidate) ([]offer, *apierr.Failure) {
	ls, err := s.st.ListingsForModel(id)
	if err != nil {
		return nil, apierr.Fail(apierr.Unavailable, "could not read the listings; try again")
	}
	byNode := map[string]*store.Listing{}
	for i := range ls {
		byNode[ls[i].Node] = &ls[i]
	}
	now := time.Now()
	table, _ := s.priceTable(now) // without one nothing is priced
	class := cmp.Or(b.class, credits.SizeS)
	small, priced := table.Price(id, credits.SizeS)
	suggested := table.PricesAt(small)
	// Only a client key with reach "market" buys: the admin key and operator keys never pay other owners' devices.
	cross := s.crossOwner(b.p) && b.p.Kind == store.KindClient
	shares := sync.OnceValue(func() store.Shares { return s.sharesWith(b.p.Owner) })
	var tiers [4][]offer
	for _, c := range cands {
		o := offer{node: c.Name, seller: s.ownerOfKey(c.KeyID), keyID: c.KeyID, rank: c.Rank, modelInfo: c.Model, lan: c.LAN, sealAlias: c.SealAlias, sealedOthers: c.SealedOthers}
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
		if !s.shareable(c.Model) || !s.revocationReady(c) { // access.go: a chat model no signed package backs stays with its owner
			continue
		}
		if b.p.Shared && c.Protected && shares().Model(c.KeyID, id) {
			o.own, o.shared, o.named, o.tier = true, true, true, tierShared
			tiers[tierShared] = append(tiers[tierShared], o)
			continue
		}
		if !cross || !priced || o.listing == nil || o.listing.Visibility != store.VisibilityMarket || !c.Protected {
			continue
		}
		if s.cfg.Market.RequireSealAlias && !c.SealAlias { // alias.go: it could only be named by its real name
			continue
		}
		o.named = shares().Device(c.KeyID)
		if !o.named && s.notOffered(c.Model, c.Device.OS) != "" { // access.go: not one of the hub's packages
			continue
		}
		if !s.perBuyerOffer(&o, b, c) { // alias.go: market.requirePerBuyerKeys
			continue
		}
		if s.sameNetwork(b.ip, c.Name) { // it would earn nothing (same_network): not offered, so it never works for free
			continue
		}
		o.tier, o.prices, o.suggested = tierPriced, s.pricesOf(table, *o.listing), suggested
		if b.run {
			o.prices, o.suggested, o.told = s.agreedPrices(b.p.KeyID, id, o, class, now)
		}
		o.quote = o.prices[class]
		tiers[tierPriced] = append(tiers[tierPriced], o)
	}
	tiers[tierPriced] = s.mayEarn(b.p.Owner, tiers[tierPriced], now)
	if len(tiers[tierOwn])+len(tiers[tierShared])+len(tiers[tierPriced]) == 0 {
		return nil, apierr.Fail(apierr.ModelNotFound, "%s", noModel(id))
	}
	if len(tiers[tierPriced]) > 0 && !b.run {
		limit := b.limit(table, id, class)
		keep, resting := upTo(tiers[tierPriced], limit), rest{}
		if !b.resting {
			keep, resting = s.mcache.rests.awake(b.p.Owner, keep, now)
		}
		if len(keep) == 0 && len(tiers[tierOwn])+len(tiers[tierShared]) == 0 {
			if resting.why != restNot {
				return nil, resting.refusal(id, now)
			}
			return nil, apierr.Fail(apierr.MaxPriceExceeded, "%s costs %s credits per request (size %s) on the cheapest shared device, more than %s", id,
				cheapest(tiers[tierPriced]), class, b.limitWords(limit))
		}
		tiers[tierPriced] = keep
	}
	var out []offer
	for t := tierOwn; t <= tierPriced; t++ {
		out = append(out, orderOffers(b.pref, tiers[t])...)
	}
	return out, nil
}

// mayEarn keeps the offers whose node may take one more small request from buyer at its price: not frozen and under the
// earn caps. A ledger error leaves all of them out.
func (s *Server) mayEarn(buyer int64, os []offer, now time.Time) []offer {
	if len(os) == 0 {
		return nil
	}
	at, amounts := make([]store.SellerNode, len(os)), make([]credits.Micro, len(os))
	for i, o := range os {
		at[i], amounts[i] = store.SellerNode{Seller: o.seller, NodeKey: o.keyID}, o.prices[credits.SizeS]
	}
	may, err := s.led().MayEarn(buyer, at, amounts, s.earnPolicy(), now)
	if err != nil {
		return nil
	}
	keep := os[:0]
	for i, o := range os {
		if may[i] {
			keep = append(keep, o)
		}
	}
	return keep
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
// never sees a payload); a sealed request runs on the node it is addressed to, the only one in os, and when that node
// is priced the table price of the envelope's size class is reserved before the request is forwarded and settled on its answer.
func (s *Server) routeCredits(ctx context.Context, ri *reqInfo, b buyer, id, ct string, body []byte, os []offer) (routed, *apierr.Failure) {
	if ri.sealedTo == "" {
		free := slices.DeleteFunc(os, func(o offer) bool { return o.tier == tierPriced })
		if len(free) == 0 {
			return routed{}, apierr.Fail(apierr.SealingRequired, "other accounts' devices take sealed requests only: %s", sealingPointer)
		}
		return s.runFree(ctx, ri, b, id, ct, body, free)
	}
	if os[0].tier != tierPriced {
		return s.runFree(ctx, ri, b, id, ct, body, os)
	}
	return s.runPriced(ctx, ri, b, id, ct, body, os[0])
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
func (s *Server) runFree(ctx context.Context, ri *reqInfo, b buyer, id, ct string, body []byte, os []offer) (routed, *apierr.Failure) {
	out, served, f := s.runOffers(ctx, ri, b, id, ct, body, os)
	if f == nil {
		if served != nil {
			out.obj.Set("price", creditPriceJSON(*served, "", ""))
		}
		out.obj.Set("charged", credits.Micro(0))
	}
	return out, f
}

// runPriced runs a sealed request on another owner's priced node: the hold is reserved before the request is
// forwarded (in the same transaction as the budget checks), settled when the node answered 2xx with a sealed
// answer, and released otherwise.
func (s *Server) runPriced(ctx context.Context, ri *reqInfo, b buyer, id, ct string, body []byte, o offer) (routed, *apierr.Failure) {
	now := time.Now()
	shown := s.shownName(o) // alias.go: never the seller's device name
	class, price := b.class, o.quote
	if !o.told {
		if s.toldFree(b.p.KeyID, id, o, now) {
			return routed{}, apierr.Fail(apierr.JobKeyUnknown, "node %s was free for this key until a moment ago; you were not charged, it can be used for credits in at most %d minutes",
				shown, int(shownFor.Minutes()))
		}
		return routed{}, apierr.Fail(apierr.JobKeyUnknown, "this key was not told the price node %s asks now; you were not charged, fetch GET /v1/sealing/keys?model=%s again", shown, id)
	}
	table, _ := s.priceTable(now) // for the limit and its version
	if _, priced := table.Price(id, class); !priced {
		return routed{}, apierr.Fail(apierr.ModelNotFound, "model %s has no price in this hub's price table", id)
	}
	limit := b.limit(table, id, class)
	if b.maxPrice == nil {
		limit = max(limit, o.suggested[class])
	}
	if price > limit {
		return routed{}, apierr.Fail(apierr.MaxPriceExceeded, "%s costs %s credits per request (size %s) on node %s, more than %s", id, price, class, shown, b.limitWords(limit))
	}
	if s.sameNetwork(ri.ip, o.node) {
		return routed{}, apierr.Fail(apierr.JobKeyUnknown, "node %s is on your network and is not offered to this key; fetch GET /v1/sealing/keys?model=%s again", shown, id)
	}
	if _, f := s.withinBudget(b, []offer{o}); f != nil { // budget.go
		return routed{}, f
	}
	ref, base, f := s.holdRef(b, ri)
	if f != nil {
		return routed{}, f
	}
	if !s.acquireInFlight(o.node) {
		return routed{}, apierr.Fail(apierr.Busy, "node %s is serving as many requests of other accounts as it takes; try again", shown).Retry(1)
	}
	release := sync.OnceFunc(func() { s.releaseInFlight(o.node) })
	defer release()
	if now := time.Now(); !o.named { // behind the slot: a run that waited for one sees how the others ended
		if r := s.mcache.rests.of(b.p.Owner, o.keyID, now); r.why != restNot {
			release() // the answer can wait for the keys of other devices
			return routed{}, s.restRefusal(ctx, b, id, shown, r, now)
		}
	}
	// No key name on a credit hold (docs/CREDITS.md: the ledger never records key names); the earn policy checks
	// the seller's freeze and caps for this size class, with its other running holds, before the request runs.
	pol := s.earnPolicy()
	_, err := s.led().Reserve(store.HoldRequest{Ref: ref, BaseRef: base, Buyer: b.p.Owner, KeyID: b.p.KeyID, Model: id,
		Source: store.HoldRelay, Amount: price, FeeBps: s.feeBps(), Seller: o.seller, Node: o.node, Listing: o.listing.ID,
		SizeClass: class, PriceVersion: table.Version, NodeKey: o.keyID, EarnPolicy: &pol,
		ExpiresAt: now.Add(time.Duration(s.cfg.Timeouts.RequestSec)*time.Second + time.Hour)})
	if errors.Is(err, store.ErrEarnCap) || errors.Is(err, store.ErrEarnFrozen) {
		return routed{}, apierr.Fail(apierr.JobKeyUnknown, "node %s takes no more requests of this size from your account now (%v); you were not charged, fetch GET /v1/sealing/keys?model=%s again", shown, err, id)
	}
	if f := s.reserveFailure(b, err, func() string {
		avail, _ := s.st.Balance(b.p.Owner)
		return insufficientMsg(id, price, class, avail)
	}); f != nil {
		return routed{}, f
	}
	rests := &s.mcache.rests
	run := rests.begin(b.p.Owner, o.keyID, time.Now())
	defer func() { rests.end(run, time.Now()) }()
	out, served, f := s.runOffers(ctx, ri, b, id, ct, body, []offer{o})
	sealed := f == nil && served != nil && out.status == 200 && sealedAnswer(out.obj)
	if !o.named {
		side, now := s.sideOf(ri, out, f, sealed), time.Now()
		if side == sideDevice && timedOut(out, f) && rests.waited(run, now) {
			side = sideNobody
		}
		rests.note(b.p.Owner, o.keyID, side, countsFor(o.modelInfo.Task == protocol.TaskChat, now.Sub(run.began)), now)
	}
	charged, ok := s.settlePriced(ref, id, o, sealed, ri.ip)
	s.creditsNudge()
	if !ok {
		return routed{}, apierr.Fail(apierr.Unavailable, "could not settle credits for this request; you were not charged, try again")
	}
	if f == nil {
		out.obj.Set("price", creditPriceJSON(o, class, table.Version))
		out.obj.Set("charged", charged)
	}
	return out, f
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
// (IPv4) or /48 (IPv6): such a request earns nothing (credits.ReleaseSameNetwork), so a priced device on the buyer's
// network is neither offered nor run. false when either is unknown.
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
	return clientip.Truncate(s.nodes.RemoteIP(node)) == c
}

// creditSealingKeys is GET /v1/sealing/keys in credits mode: the job keys in tier order, each with its "price"
// ({"own": true}, {"shared": true} or {"credits": {"S", "M", "L"}}). What is listed is remembered (shown.go): a run of this
// key pays at most that.
func (s *Server) creditSealingKeys(ctx context.Context, w http.ResponseWriter, ri *reqInfo, id string) {
	b, now := s.buyerOf(ri), time.Now()
	os, f := s.keyOffers(ctx, b, id, now)
	if f != nil {
		fail(w, ri, f, apierr.Write)
		return
	}
	keys := []map[string]any{}
	for _, o := range os {
		price := map[string]any{"credits": o.prices}
		switch o.tier {
		case tierOwn:
			price = map[string]any{"own": true}
		case tierShared:
			price = map[string]any{"shared": true}
		}
		s.noteShownPrice(b.p.KeyID, id, o.offer, now)
		fp := o.jobKey.Fingerprint()
		keys = append(keys, map[string]any{"node": s.bindingName(o.offer), "jobKey": o.jobKey, "fingerprint": fp, "short": sealing.Short(fp), "task": o.modelInfo.Task, "price": price}) // alias.go
	}
	writeJSON(w, 200, map[string]any{"model": id, "keys": keys})
}

type keyOffer struct {
	offer
	jobKey *sealing.JobKey
}

// keyOffers are the offers of model id that b can seal a request to now, in tier order. Left out are devices without a job
// key for b, and of the priced ones those that cost more than the key pays or the available balance covers for the
// request's size class, that are at their in-flight cap, that rest for b, or that this key was told lately are free. When
// that leaves none, the failure says what b can do about it: wait, or pay more.
func (s *Server) keyOffers(ctx context.Context, b buyer, id string, now time.Time) ([]keyOffer, *apierr.Failure) {
	b.resting = true // told apart below, next to what else leaves a device out
	os, f := s.offers(b, id, s.nodes.Candidates(id))
	if f != nil && f.Code == apierr.MaxPriceExceeded {
		return nil, f
	}
	var avail credits.Micro
	if slices.ContainsFunc(os, func(o offer) bool { return o.tier == tierPriced }) {
		bal, err := s.st.Balance(b.p.Owner)
		if err != nil {
			return nil, apierr.Fail(apierr.Unavailable, "could not read the balance; try again")
		}
		avail = bal
	}
	awake, resting := s.mcache.rests.awake(b.p.Owner, slices.Clone(os), now)
	var out []keyOffer
	var dear []offer
	full := false
	jks := s.offerJobKeys(ctx, awake) // sealed.go: per-buyer bundles where they apply
	for i, o := range awake {
		if jks[i] == nil || o.tier == tierPriced && s.toldFree(b.p.KeyID, id, o, now) {
			continue
		}
		if o.tier == tierPriced {
			if o.quote > avail {
				dear = append(dear, o)
				continue
			}
			if !s.inFlightRoom(o.node) {
				full = true
				continue
			}
		}
		out = append(out, keyOffer{o, jks[i]})
	}
	if len(out) > 0 {
		return out, nil
	}
	if full {
		return nil, apierr.Fail(apierr.Busy, "every device that takes your requests for %s is serving as many requests of other accounts as it takes; try again", id).Retry(1)
	}
	if _, r := s.mcache.rests.awake(b.p.Owner, upTo(os, avail), now); r.why != restNot { // one that b can pay comes back
		return nil, r.refusal(id, now)
	}
	if len(dear) > 0 {
		return nil, apierr.Fail(apierr.InsufficientCredits, "%s", insufficientMsg(id, cheapest(dear), b.class, avail))
	}
	if resting.why != restNot {
		return nil, resting.refusal(id, now)
	}
	return nil, nil
}
