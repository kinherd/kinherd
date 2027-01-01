// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/market"
	"kinherd.dev/hub/server/internal/nodes"
	"kinherd.dev/hub/server/internal/packages"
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

// marketCache keeps short-lived lookups off the request path: key → owner and the registry's p50 per model.
type marketCache struct {
	mu       sync.Mutex
	owners   map[int64]ownerEntry
	registry map[string]registryEntry
	// The price table in force (credits_prices.go), read again after pricesExp.
	prices    credits.PriceTable
	pricesOK  bool
	pricesExp time.Time
	// inFlight counts other owners' credit requests per node (market.nodeInFlight, credits_market.go).
	inFlight map[string]int
	// manifests: id@version → the SHA-256 of its manifest in the package store ("" = not there), for shareable.
	manifests map[string]manifestEntry
	// manifestGen counts invalidations: a lookup that raced with one is not cached.
	manifestGen uint64
}

type manifestEntry struct {
	sha256, task string
	exp          time.Time
}

type ownerEntry struct {
	owner int64
	exp   time.Time
}

type registryEntry struct {
	results []store.Result
	exp     time.Time
}

// ownerOfKey returns the owner of a node's key (HomeOwner for key 0). On a database error it returns -1, an owner
// nobody is, so the node is left out rather than attributed to the operator.
func (s *Server) ownerOfKey(id int64) int64 {
	now := time.Now()
	s.mcache.mu.Lock()
	if e, ok := s.mcache.owners[id]; ok && now.Before(e.exp) {
		s.mcache.mu.Unlock()
		return e.owner
	}
	s.mcache.mu.Unlock()
	o, err := s.st.KeyOwner(id)
	if err != nil {
		return -1 // not cached: the next lookup tries again
	}
	s.mcache.mu.Lock()
	if s.mcache.owners == nil || len(s.mcache.owners) > 10000 {
		s.mcache.owners = map[int64]ownerEntry{}
	}
	s.mcache.owners[id] = ownerEntry{o, now.Add(5 * time.Second)}
	s.mcache.mu.Unlock()
	return o
}

func (s *Server) invalidateMarketCache() {
	s.mcache.mu.Lock()
	s.mcache.owners, s.mcache.registry, s.mcache.manifests = nil, nil, nil
	s.mcache.manifestGen++
	s.mcache.mu.Unlock()
}

// afterManifestRead runs between a store read and caching its result (tests).
var afterManifestRead func()

// storeManifest is the SHA-256 and task of id@version's manifest in the package store, "" when it is not there
// (cached for a minute; package uploads and deletes clear the cache).
func (s *Server) storeManifest(id, version string) (string, string) {
	k, now := id+"@"+version, time.Now()
	s.mcache.mu.Lock()
	if e, ok := s.mcache.manifests[k]; ok && now.Before(e.exp) {
		s.mcache.mu.Unlock()
		return e.sha256, e.task
	}
	gen := s.mcache.manifestGen
	s.mcache.mu.Unlock()
	var e manifestEntry
	if s.pkgs != nil {
		p, err := s.pkgs.Get(id, version)
		switch {
		case err == nil && !s.packageTrusted(p): // not signed by a key the hub trusts now: not there for sharing
		case err == nil:
			sum := sha256.Sum256(p.Manifest)
			e.sha256, e.task = hex.EncodeToString(sum[:]), p.Task
		case !errors.Is(err, packages.ErrNotFound):
			return "", "" // a read error: not shared now, and not cached
		}
	}
	e.exp = now.Add(time.Minute)
	if afterManifestRead != nil {
		afterManifestRead()
	}
	s.mcache.mu.Lock()
	if gen == s.mcache.manifestGen { // no upload or delete meanwhile: the answer is still the store's
		if s.mcache.manifests == nil || len(s.mcache.manifests) > 10000 {
			s.mcache.manifests = map[string]manifestEntry{}
		}
		s.mcache.manifests[k] = e
	}
	s.mcache.mu.Unlock()
	return e.sha256, e.task
}

// registryP50 is the newest benchmark p50 of model on a device like dev ("works" or "tweaks"), 0 when none.
func (s *Server) registryP50(model string, dev protocol.Device) float64 {
	p, _ := s.registryOf(model, dev)
	return p
}

// registryOf is the registry's latest benchmark of model on this device (manufacturer and model): its p50 (0 when
// none) and the backend it ran on ("" when none).
func (s *Server) registryOf(model string, dev protocol.Device) (float64, string) {
	now := time.Now()
	s.mcache.mu.Lock()
	e, ok := s.mcache.registry[model]
	s.mcache.mu.Unlock()
	if !ok || now.After(e.exp) {
		res, _ := s.st.Results(store.Filter{Model: model, Latest: true, Limit: 2000})
		e = registryEntry{res, now.Add(time.Minute)}
		s.mcache.mu.Lock()
		if s.mcache.registry == nil {
			s.mcache.registry = map[string]registryEntry{}
		}
		s.mcache.registry[model] = e
		s.mcache.mu.Unlock()
	}
	p50, backend := 0.0, ""
	for _, r := range e.results {
		if r.Status == "fails" || !strings.EqualFold(r.Device.Manufacturer, dev.Manufacturer) || !strings.EqualFold(r.Device.Model, dev.Model) {
			continue
		}
		if r.P50MS != nil && p50 == 0 {
			p50 = *r.P50MS
			if r.Backend != "" {
				backend = r.Backend // the backend of the result whose latency is used
			}
		}
		if backend == "" {
			backend = r.Backend
		}
	}
	return p50, backend
}

// latencyOf is the best p50 estimate for model on a node: live EWMA, else the registry, else 0.
func (s *Server) latencyOf(model string, live float64, dev protocol.Device) (float64, string) {
	if live > 0 {
		return live, "live"
	}
	if p := s.registryP50(model, dev); p > 0 {
		return p, "registry"
	}
	return 0, "default"
}

// marketEnabled reports whether the cross-owner marketplace is on (market.enabled / AIGW_MARKETPLACE).
func (s *Server) marketEnabled() bool { return s.cfg.Market.Enabled }

// crossOwner reports whether p's requests may run on other owners' nodes: only with the marketplace on and a key
// whose reach is "market". The admin key is the hub operator and is never limited (it is not a market buyer).
func (s *Server) crossOwner(p *auth.Principal) bool {
	return s.marketEnabled() && p.Reach == store.ReachMarket
}

// marketDisabled answers a market-only endpoint while the marketplace is off; true when it did.
func (s *Server) marketDisabled(w http.ResponseWriter) bool {
	if s.marketEnabled() {
		return false
	}
	apierr.Write(w, apierr.MarketDisabled, "the marketplace is off on this hub (market.enabled / AIGW_MARKETPLACE); requests only run on your own nodes")
	return true
}

// offer is one listing a buyer may use.
type offer struct {
	node      string
	seller    int64
	listing   *store.Listing // nil: implicit private listing (the owner's own keys, free)
	own       bool           // the buyer's own node, or one shared with the buyer in a trusted group: never charged
	shared    bool           // a device another account shares with the buyer's owner (docs/GROUPS.md)
	quote     credits.Micro  // most the buyer pays per request (0 when own)
	latency   float64
	rank      int
	modelVer  string
	modelInfo protocol.Model
	lan       bool  // the node's link to the hub is on the LAN (nodes.Candidate.LAN)
	keyID     int64 // the node's key id
	tier      int   // credits mode: tierOwn, tierShared or tierPriced (credits_market.go); 0 otherwise
	sealAlias bool  // the node opens requests bound to its alias (protocol.FeatureSealAlias; alias.go)
	// pseudo: with per-buyer keys, the buyer's pseudonym for another account's device that offers them: the buyer
	// gets that device's per-buyer bundle and alias (alias.go). "" otherwise.
	pseudo string
	// named: the buyer knows this device by its real name (its own, or shared with the buyer's account in a
	// trusted group for any model), so every answer to the buyer names it so (alias.go)
	named bool
}

func (o offer) listingID() any {
	if o.listing == nil {
		return nil
	}
	return o.listing.ID
}

// priceJSON is the "price" object of a route candidate or run answer.
func (o offer) priceJSON() map[string]any {
	m := map[string]any{"credits": o.quote, "listing": o.listingID()}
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
			latencyMS = market.DefaultLatencyMS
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

// buyer is who pays and how they choose.
type buyer struct {
	p        *auth.Principal
	pref     string
	maxPrice *credits.Micro
	ip       string // the client's address: priced devices on the same network are not offered (credits_market.go)
}

func (s *Server) buyerOf(ri *reqInfo) buyer {
	b := buyer{p: ri.principal, pref: ri.pref, maxPrice: ri.maxPrice, ip: ri.ip}
	if b.p == nil {
		b.p = &auth.Principal{Name: "admin", Kind: auth.KindAdmin, Owner: store.HomeOwner}
	}
	if b.pref == "" {
		b.pref = b.p.Routing
	}
	if b.pref == "" {
		b.pref = store.RoutingBalanced
	}
	if b.maxPrice == nil {
		b.maxPrice = b.p.MaxPrice
	}
	return b
}

// offers lists the buyer's eligible listings for model id among cands (the hub's ranking), best first for the
// buyer's preference. It fails with model_not_found when the buyer may use none, max_price_exceeded when every
// visible one costs more than maxPrice.
func (s *Server) offers(b buyer, id string, cands []nodes.Candidate) ([]offer, *apierr.Failure) {
	if s.creditsMode() {
		return s.creditOffers(b, id, cands) // credits_market.go: own, group-shared, then priced from the table
	}
	ls, err := s.st.ListingsForModel(id)
	if err != nil {
		return nil, apierr.Fail(apierr.Unavailable, "could not read the listings; try again")
	}
	byNode := map[string]*store.Listing{}
	for i := range ls {
		byNode[ls[i].Node] = &ls[i]
	}
	// The admin key is the operator's: it reaches the operator's own nodes, and other owners' nodes only through
	// their market listings like any buyer. Accounts' devices never get the operator's traffic by default
	// (docs/ACCOUNTS.md).
	cross := s.crossOwner(b.p)
	var visible, out []offer
	for _, c := range cands {
		o := offer{node: c.Name, seller: s.ownerOfKey(c.KeyID), keyID: c.KeyID, rank: c.Rank, modelInfo: c.Model, lan: c.LAN, sealAlias: c.SealAlias}
		o.latency, _ = s.latencyOf(id, c.LatencyMS, c.Device)
		if l := byNode[c.Name]; l != nil && l.Owner == o.seller { // a listing left over from a previous owner is void
			o.listing = l
		}
		if o.listing != nil && !o.listing.Enabled {
			continue
		}
		o.own = o.seller == b.p.Owner
		if !o.own && (!s.shareable(c.Model) || !s.revocationReady(c)) { // a chat model no signed package backs stays with its owner
			continue
		}
		if !o.own && b.p.Shared && c.Protected && s.groupsEnabled() { // trusted groups: free, after the buyer's own devices
			if ok, err := s.st.SharedWith(b.p.Owner, c.KeyID, id); err == nil && ok {
				o.own, o.shared = true, true
			}
		}
		o.named = o.own || s.knowsDevice(b.p.Owner, c.KeyID)
		if !o.own && (!cross || o.listing == nil || o.listing.Visibility != store.VisibilityMarket) {
			continue
		}
		if !o.own && !c.Protected { // a node that reports no owner protections is never offered to other owners
			continue
		}
		if !o.own && s.cfg.Market.RequireSealAlias && !c.SealAlias { // alias.go: it could only be named by its real name
			continue
		}
		if !o.own && !s.perBuyerOffer(&o, b, c) { // alias.go: market.requirePerBuyerKeys
			continue
		}
		if !o.own {
			o.quote = s.quoteOf(*o.listing, o.latency)
		}
		visible = append(visible, o)
	}
	if len(visible) == 0 {
		return nil, apierr.Fail(apierr.ModelNotFound, "no model %q available to this token", id)
	}
	for _, o := range visible {
		if b.maxPrice == nil || o.quote <= *b.maxPrice {
			out = append(out, o)
		}
	}
	if len(out) == 0 {
		return nil, apierr.Fail(apierr.MaxPriceExceeded, "every listing of %s costs more than maxPrice %s per request (cheapest %s)", id, *b.maxPrice, cheapest(visible))
	}
	return ownFirst(orderOffers(b.pref, out)), nil
}

// shareable reports whether mo may serve another owner's job (through trusted groups or the market). Every
// task but chat may. A chat model needs positive evidence that it is a signed package: the node reports the
// SHA-256 of the signed manifest it loaded, and it equals the manifest of id@version in the hub's package store,
// a chat package. Without it (a GGUF file on the owner's disk, an older node, another model under a package's
// name) it is for its owner only (docs/LLM.md, "Shared serving"). The digest is the node's claim that it runs
// the signed package, not an attestation: a dishonest node can repeat a digest it read from the store.
func (s *Server) shareable(mo protocol.Model) bool {
	if s.revocationsStale(time.Now()) != "" || s.modelRevoked(mo) { // revocations.go: fail closed for other owners
		return false
	}
	if mo.Task != protocol.TaskChat {
		return true
	}
	if mo.Local || mo.ManifestSHA256 == "" {
		return false
	}
	sum, task := s.storeManifest(mo.ID, mo.Version)
	return sum != "" && task == protocol.TaskChat && subtle.ConstantTimeCompare([]byte(sum), []byte(mo.ManifestSHA256)) == 1
}

// ownFirst keeps the order but moves devices shared through trusted groups after the buyer's own and listed ones,
// so a shared device is only used when nothing of the buyer's own can serve.
func ownFirst(os []offer) []offer {
	out := make([]offer, 0, len(os))
	for _, o := range os {
		if !o.shared {
			out = append(out, o)
		}
	}
	for _, o := range os {
		if o.shared {
			out = append(out, o)
		}
	}
	return out
}

// groupsEnabled: trusted groups need accounts (docs/GROUPS.md).
func (s *Server) groupsEnabled() bool { return s.cfg.Accounts.Enabled && s.cfg.Groups.Enabled }

func cheapest(os []offer) credits.Micro {
	c := os[0].quote
	for _, o := range os {
		c = min(c, o.quote)
	}
	return c
}

func orderOffers(pref string, os []offer) []offer {
	opts := make([]market.Option, len(os))
	byNode := map[string]offer{}
	for i, o := range os {
		opts[i] = market.Option{Node: o.node, Quote: o.quote, LatencyMS: o.latency, Rank: o.rank}
		byNode[o.node] = o
	}
	out := make([]offer, 0, len(os))
	for _, x := range market.Order(pref, opts) {
		out = append(out, byNode[x.Node])
	}
	return out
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
// attempt.
func (s *Server) holdRef(b buyer, ri *reqInfo) (ref, base string, f *apierr.Failure) {
	base = fmt.Sprintf("r:%d:%s", b.p.KeyID, ri.id)
	if h, err := s.st.LatestHold(base); err == nil && h.State != store.HoldRefunded {
		return "", "", apierr.Fail(apierr.DuplicateRequest, "a request with this X-Request-ID was already charged or is still running; send a new X-Request-ID")
	}
	if n, _ := s.st.CountHolds(base); n > 0 {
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

// routeMarket is route() with the marketplace: eligible listings only, credits held around the run.
func (s *Server) routeMarket(ctx context.Context, ri *reqInfo, id, ct string, body []byte) (routed, *apierr.Failure) {
	b := s.buyerOf(ri)
	os, f := s.offers(b, id, s.nodes.Candidates(id))
	if f != nil {
		return routed{}, f
	}
	if s.creditsMode() {
		s.noteShown(ri, os) // alias.go: answers name other accounts' devices by their alias
	}
	if b.p.Local { // local only (local.go): the client and the node must both be on the LAN
		if os, f = localRelayOffers(ri, id, os); f != nil {
			return routed{}, f
		}
	}
	if s.creditsMode() {
		return s.routeCredits(ctx, ri, b, id, ct, body, os) // credits_market.go
	}
	if os, f = s.affordable(b, os); f != nil {
		return routed{}, f
	}
	if os, f = s.withinBudget(b, os); f != nil { // budget.go
		return routed{}, f
	}
	s.noteShown(ri, os)
	ref, f := s.relayHold(b, ri, id, os)
	if f != nil {
		return routed{}, f
	}
	out, served, f := s.runOffers(ctx, ri, b, id, ct, body, os)
	charged := s.settleRelay(ref, served, f == nil && out.status == 200, out.took)
	if f == nil {
		if served != nil {
			out.obj.Set("price", served.priceJSON())
		}
		out.obj.Set("charged", charged)
	}
	return out, f
}

// runOffers runs the request on the best free node of os and counts its tokens, also when the run ended midway
// (budget.go). served is the offer that answered or was working when it ended.
func (s *Server) runOffers(ctx context.Context, ri *reqInfo, b buyer, id, ct string, body []byte, os []offer) (out routed, served *offer, f *apierr.Failure) {
	names := make([]string, len(os))
	for i := range os {
		names[i] = os[i].node
	}
	out, res, f := s.runOn(ctx, ri, id, ct, body, localSelector(names, b.p.Local))
	nodeOwner := int64(-1)
	if i := slices.Index(names, res.Node); i >= 0 {
		served, nodeOwner = &os[i], os[i].seller
	}
	if f == nil {
		s.countUsage(b.p, nodeOwner, ri, res, &out)
	} else if res.Node != "" {
		s.countPartialUsage(b.p, nodeOwner, ri, res) // cancelled, timed out or lost midway: the node still worked
	}
	return out, served, f
}

// expireHolds refunds holds nobody settled (the unused rest of direct tickets at expiry + holdGraceSeconds,
// crashed relay requests) at start and then periodically (every 30 s, or a quarter of the grace when shorter).
func (s *Server) expireHolds(ctx context.Context) {
	every := min(30*time.Second, max(s.holdGrace()/4, time.Second))
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		s.sweepHolds(time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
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

// parseBuyerHeaders reads the per-call overrides X-Max-Price (credits) and X-Routing.
func parseBuyerHeaders(r *http.Request, ri *reqInfo) string {
	if v := strings.TrimSpace(r.Header.Get("X-Max-Price")); v != "" {
		m, err := credits.Parse(v)
		if err != nil || m < 0 {
			return "X-Max-Price: credits per request, a decimal with at most 6 decimals"
		}
		ri.maxPrice = &m
	}
	if v := strings.TrimSpace(r.Header.Get("X-Routing")); v != "" {
		if !store.ValidRouting(v) {
			return `X-Routing: "cheapest", "fastest" or "balanced"`
		}
		ri.pref = v
	}
	return ""
}

// --- owner-scoped API ---

// ownerScope is the owner whose data a call reads: the key's owner, or ?owner= for the admin key (default 1).
func (s *Server) ownerScope(w http.ResponseWriter, r *http.Request, p *auth.Principal) (int64, bool) {
	o := p.Owner
	if p.Kind == auth.KindAdmin {
		o = store.HomeOwner
		if v := r.URL.Query().Get("owner"); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				apierr.Write(w, apierr.BadRequest, "owner: an owner id")
				return 0, false
			}
			o = n
		}
	}
	if _, err := s.st.Owner(o); err != nil {
		apierr.Write(w, apierr.NotFound, "no such owner")
		return 0, false
	}
	return o, true
}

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
}

// suggestion prices model on a node from what the hub knows.
func (s *Server) suggestion(node, model, backend string, live float64, dev protocol.Device, market_ []store.Listing) market.Suggestion {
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
// else the device's accelerators (market.ClassOf).
func (s *Server) classOf(model, liveBackend string, dev protocol.Device) string {
	if c := market.BackendClass(liveBackend); c != "" {
		return c
	}
	_, reg := s.registryOf(model, dev)
	return market.ClassOf("", reg, dev.Accelerators)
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
				Suggestion: s.suggestion(n.Name, m.ID, m.Backend, n.LatencyMS[m.ID], n.Device, mkt)}
			rows = append(rows, row)
		}
	}
	for _, l := range own { // listings of nodes that are offline now
		if k := l.Node + "\x00" + l.Model; !seen[k] {
			rows = append(rows, listingRow{Node: l.Node, Model: l.Model, Class: market.ClassCPU, Listing: explicit[k],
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
	if err != nil {
		return bad(apierr.NotFound, "no node named "+trunc(in.Node, 64))
	}
	switch {
	case p.Kind == auth.KindAdmin:
	case p.Kind == store.KindNode && p.Name == in.Node && p.Owner == owner:
	case p.Kind == store.KindClient && owner == p.Owner && hasScope(p, ScopeListingsWrite):
	default:
		return bad(apierr.Forbidden, "only the admin, the node's own key or a client key of its owner with scope "+ScopeListingsWrite+" may change this listing")
	}
	cur := store.Listing{Owner: owner, Node: in.Node, Model: in.Model, Enabled: true, Visibility: store.VisibilityPrivate}
	if ls, err := s.st.ListingsForOwner(owner); err == nil {
		for _, l := range ls {
			if l.Node == in.Node && l.Model == in.Model {
				cur = l
			}
		}
	}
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
		return bad(apierr.BadRequest, `visibility: "private" or "market"`)
	}
	if s.creditsMode() { // prices come from the table (docs/CREDITS.md): an owner only turns a device × model on or off
		cur.Price, cur.PerSecond = 0, 0
		if cur.Visibility == store.VisibilityMarket {
			t, ok := s.priceTable(time.Now())
			if _, priced := t.Price(in.Model, credits.SizeS); !ok || !priced {
				return bad(apierr.BadRequest, fmt.Sprintf("%s has no price in this hub's price table; it can only be shared for credits once it has one", in.Model))
			}
		}
		cur.Owner = owner
		l, err := s.st.UpsertListing(cur)
		if err != nil {
			return bad(apierr.BadRequest, err.Error())
		}
		return l, nil, ""
	}
	lo, hi := s.cfg.Market.Limits(in.Model)
	minP, maxP := credits.FromFloat(lo), credits.FromFloat(hi)
	if cur.Price > maxP || cur.PerSecond > maxP || cur.Price < 0 || cur.PerSecond < 0 {
		return bad(apierr.BadRequest, fmt.Sprintf("price: at most %s credits per request (and per second) for %s", maxP, in.Model))
	}
	if cur.Visibility == store.VisibilityMarket && cur.Price < minP {
		return bad(apierr.BadRequest, fmt.Sprintf("price: a market listing of %s costs at least %s credits per request", in.Model, minP))
	}
	cur.Owner = owner
	l, err := s.st.UpsertListing(cur)
	if err != nil {
		return bad(apierr.BadRequest, err.Error())
	}
	return l, nil, ""
}

func hasScope(p *auth.Principal, scope string) bool {
	for _, sc := range p.Scopes {
		if sc == scope {
			return true
		}
	}
	return false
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

// adminMarket serves /v1/admin/owners… and /v1/admin/market.
func (s *Server) adminMarket(w http.ResponseWriter, r *http.Request, path string) {
	switch {
	case path == "/market":
		switch r.Method {
		case http.MethodGet:
		case http.MethodPut:
			body, ok := readBody(w, r, 4<<10, apierr.Write)
			if !ok {
				return
			}
			var in struct {
				FeePercent *float64 `json:"feePercent"`
			}
			if err := json.Unmarshal(body, &in); err != nil || in.FeePercent == nil || *in.FeePercent < 0 || *in.FeePercent > 100 {
				apierr.Write(w, apierr.BadRequest, `body: {"feePercent": 0..100}`)
				return
			}
			if err := s.st.SetMeta(metaFeeBps, strconv.FormatInt(int64(math.Round(*in.FeePercent*100)), 10)); err != nil {
				apierr.Write(w, apierr.Internal, "saving the fee failed")
				return
			}
		default:
			notAllowed(w, "GET, PUT", false)
			return
		}
		writeJSON(w, 200, s.marketStatus())
	case path == "/owners":
		switch r.Method {
		case http.MethodGet:
			os, err := s.st.Owners()
			if err != nil {
				apierr.Write(w, apierr.Internal, "owners query failed")
				return
			}
			writeJSON(w, 200, map[string]any{"owners": os})
		case http.MethodPost:
			body, ok := readBody(w, r, 4<<10, apierr.Write)
			if !ok {
				return
			}
			var in struct {
				Name string `json:"name"`
			}
			if err := json.Unmarshal(body, &in); err != nil {
				apierr.Write(w, apierr.BadRequest, `body: {"name"}`)
				return
			}
			o, err := s.st.CreateOwner(in.Name)
			if errors.Is(err, store.ErrOwnerExists) {
				apierr.Write(w, apierr.Conflict, err.Error())
				return
			}
			if err != nil {
				apierr.Write(w, apierr.BadRequest, err.Error())
				return
			}
			writeJSON(w, 201, map[string]any{"owner": o})
		default:
			notAllowed(w, "GET, POST", false)
		}
	case strings.HasPrefix(path, "/owners/"):
		idStr, action, _ := strings.Cut(strings.TrimPrefix(path, "/owners/"), "/")
		id, err := strconv.ParseInt(idStr, 10, 64)
		if err != nil {
			apierr.Write(w, apierr.NotFound, "unknown endpoint "+trunc(r.URL.Path, 80))
			return
		}
		o, err := s.st.Owner(id)
		if err != nil {
			apierr.Write(w, apierr.NotFound, "no owner with id "+idStr)
			return
		}
		switch {
		case action == "" && r.Method == http.MethodGet:
			writeJSON(w, 200, map[string]any{"owner": o})
		case action == "grant" && r.Method == http.MethodPost:
			body, ok := readBody(w, r, 4<<10, apierr.Write)
			if !ok {
				return
			}
			var in struct {
				Credits credits.Micro `json:"credits"`
				Memo    string        `json:"memo"`
				Ref     string        `json:"ref"`
			}
			if err := json.Unmarshal(body, &in); err != nil || in.Credits <= 0 || len(in.Memo) > 200 || len(in.Ref) > 64 {
				apierr.Write(w, apierr.BadRequest, `body: {"credits": more than 0, "memo"?, "ref"? (idempotency key)}`)
				return
			}
			if in.Ref == "" {
				in.Ref = randomToken()[:32]
			}
			if in.Memo == "" {
				in.Memo = "admin top-up"
			}
			err := s.st.Grant(id, in.Credits, in.Ref, in.Memo)
			if err != nil && !errors.Is(err, store.ErrDuplicate) {
				apierr.Write(w, apierr.BadRequest, err.Error())
				return
			}
			o, _ = s.st.Owner(id)
			writeJSON(w, 200, map[string]any{"owner": o, "duplicate": errors.Is(err, store.ErrDuplicate)})
		case action == "keys" && r.Method == http.MethodPost:
			body, ok := readBody(w, r, 64<<10, apierr.Write)
			if !ok {
				return
			}
			var nk store.NewKey
			dec := json.NewDecoder(strings.NewReader(string(body)))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&nk); err != nil {
				apierr.Write(w, apierr.BadRequest, "body: "+err.Error())
				return
			}
			nk.Owner = id
			s.createKey(w, nk)
		default:
			apierr.Write(w, apierr.NotFound, "unknown endpoint "+trunc(r.URL.Path, 80))
		}
	default:
		apierr.Write(w, apierr.NotFound, "unknown endpoint "+trunc(r.URL.Path, 80))
	}
}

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

// publicMarket is GET /public/v1/market: what the market offers, without node names, owners or addresses.
func (s *Server) publicMarket() any {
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
	table, credited := credits.PriceTable{}, s.creditsMode()
	if credited {
		table, credited = s.priceTable(time.Now())
	}
	for _, l := range ls {
		n, ok := snap[l.Node]
		if !ok || !n.Online || n.Pending || n.Protections == nil || !n.Protections.Serving || s.ownerOfKey(n.KeyID) != l.Owner {
			continue
		}
		if s.creditsMode() { // prices come from the table (size S); a model without one is not offered
			p, ok := table.Price(l.Model, credits.SizeS)
			if !credited || !ok {
				continue
			}
			l.Price = p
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
	type row struct {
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
	out := []row{}
	for id, a := range byModel {
		sort.Slice(a.prices, func(i, j int) bool { return a.prices[i] < a.prices[j] })
		r := row{Model: id, Version: a.version, Task: a.task, Listings: len(a.prices), MinPrice: a.prices[0], MaxPrice: a.prices[len(a.prices)-1],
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
	return map[string]any{"models": out, "feePercent": float64(s.feeBps()) / 100, "currency": "credits"}
}

// visibleTo reports whether the buyer may use model id on any node (for model listings).
func (s *Server) visibleTo(p *auth.Principal, id string) bool {
	if p.Kind == auth.KindAdmin {
		return true
	}
	return len(s.visibleNodes(p, id)) > 0
}

// visibleNodes maps the routable nodes on which p may use model id (its owner's own nodes and enabled market
// listings, whatever the price) to the name p sees (alias.go: another account's device by its alias); nil for the
// admin, who sees every node.
func (s *Server) visibleNodes(p *auth.Principal, id string) map[string]string {
	if p.Kind == auth.KindAdmin {
		return nil
	}
	os, _ := s.offers(buyer{p: p, pref: store.RoutingBalanced}, id, s.nodes.Candidates(id))
	out := map[string]string{}
	for _, o := range os {
		out[o.node] = s.shownName(o)
	}
	return out
}

// visibleModel is model id as p may see it: the description from the best node p may use and the names of those
// nodes as p sees them (another account's device by its alias); false when there is none.
func (s *Server) visibleModel(p *auth.Principal, id string) (protocol.Model, []string, bool) {
	if p.Kind == auth.KindAdmin {
		return s.nodes.Model(id)
	}
	vis := s.visibleNodes(p, id)
	var mo protocol.Model
	names := []string{}
	for _, c := range s.nodes.Candidates(id) {
		if shown, ok := vis[c.Name]; ok {
			if len(names) == 0 {
				mo = c.Model
			}
			names = append(names, shown)
		}
	}
	return mo, names, len(names) > 0
}

// listingIndex maps node + "\x00" + model to its listing.
func (s *Server) listingIndex() map[string]store.Listing {
	ls, _ := s.st.AllListings()
	m := make(map[string]store.Listing, len(ls))
	for _, l := range ls {
		m[l.Node+"\x00"+l.Model] = l
	}
	return m
}

// nodeModelVisible reports whether p may see model id on a node of owner (any state: also offline or busy
// nodes): the owner's own nodes unless the listing is paused, other owners' nodes only with an enabled market
// listing.
func (s *Server) nodeModelVisible(p *auth.Principal, node string, owner int64, mo protocol.Model, listings map[string]store.Listing) bool {
	id := mo.ID
	if p.Kind == auth.KindAdmin { // the operator sees every node (management view); routing is limited in offers()
		return true
	}
	l, listed := listings[node+"\x00"+id]
	if owner == p.Owner {
		return !listed || l.Owner != owner || l.Enabled // a paused listing hides it from its owner too
	}
	return s.crossOwner(p) && listed && l.Owner == owner && l.Enabled && l.Visibility == store.VisibilityMarket && s.shareable(mo)
}
