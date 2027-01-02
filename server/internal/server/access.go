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
	"iter"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/devclass"
	"kinherd.dev/hub/server/internal/jsonobj"
	"kinherd.dev/hub/server/internal/nodes"
	"kinherd.dev/hub/server/internal/packages"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

// Who may use what: which owner a device belongs to, which devices and models a key sees and may run on, and the run
// among them. Every hub needs these rules, with the marketplace on or off; prices and credits are in market.go. Pausing
// one model on one device is a listing with enabled false, so the listings are read with the marketplace off too.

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
	shown    map[shownKey]shownPrices // shown.go
	// manifests: id@version → the SHA-256 of its manifest in the package store ("" = not there), for shareable.
	manifests map[string]manifestEntry
	// manifestGen counts invalidations: a lookup that raced with one is not cached.
	manifestGen uint64
	rests       restBook // market_rest.go; it has a lock of its own
}

type manifestEntry struct {
	sha256, task string
	exp          time.Time
}

type ownerEntry struct {
	owner int64
	exp   time.Time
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

// crossOwner reports whether p's requests may run on other owners' nodes: only with the marketplace on and a key
// whose reach is "market". The admin key is the hub operator and is never limited (it is not a market buyer).
func (s *Server) crossOwner(p *auth.Principal) bool {
	return s.marketEnabled() && p.Reach == store.ReachMarket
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
	modelInfo protocol.Model
	lan       bool  // the node's link to the hub is on the LAN (nodes.Candidate.LAN)
	keyID     int64 // the node's key id
	tier      int   // credits mode: tierOwn, tierShared or tierPriced (credits_market.go); 0 otherwise
	sealAlias bool  // the node opens requests bound to its alias (protocol.FeatureSealAlias; alias.go)
	// the node refuses an unsealed chat of another owner (protocol.FeatureSealedOthers)
	sealedOthers bool
	// pseudo: with per-buyer keys, the buyer's pseudonym for another account's device that offers them: the buyer
	// gets that device's per-buyer bundle and alias (alias.go). "" otherwise.
	pseudo string
	// named: the buyer knows this device by its real name (its own, or shared with the buyer's account in a
	// trusted group for any model), so every answer to the buyer names it so (alias.go)
	named bool
	// credits mode, a priced device: what it asks per size class and what the table suggests; for a sealed run both as
	// the key was told them, and whether it was (shown.go, agreedPrices)
	prices, suggested credits.Prices
	told              bool
}

// buyer is who pays and how they choose.
type buyer struct {
	p        *auth.Principal
	pref     string
	maxPrice *credits.Micro
	class    credits.SizeClass // of the request; "" = small
	run      bool              // a sealed run, addressed to one device
	resting  bool              // also devices that rest for the buyer (market_rest.go)
	ip       string            // the client's address: priced devices on the same network are not offered (credits_market.go)
}

func (s *Server) buyerOf(ri *reqInfo) buyer {
	b := buyer{p: ri.principal, pref: ri.pref, maxPrice: ri.maxPrice, class: ri.class, run: ri.sealedRun, ip: ri.ip}
	if b.p == nil {
		b.p = &auth.Principal{Name: "admin", Kind: auth.KindAdmin, Owner: store.HomeOwner}
	}
	if b.pref == "" {
		b.pref = b.p.Routing
	}
	if b.pref == "" {
		b.pref = store.RoutingBalanced
	}
	// The header of a request replaces the key's limit; in credits mode it can only lower it.
	if k := b.p.MaxPrice; b.maxPrice == nil || s.creditsMode() && k != nil && *k < *b.maxPrice {
		b.maxPrice = k
	}
	return b
}

// offerOf is what an offer of model id takes from the device c, whoever asks.
func (s *Server) offerOf(id string, c nodes.Candidate) offer {
	o := offer{node: c.Name, seller: s.ownerOfKey(c.KeyID), keyID: c.KeyID, rank: c.Rank, modelInfo: c.Model, lan: c.LAN,
		sealAlias: c.SealAlias, sealedOthers: c.SealedOthers}
	o.latency, _ = s.latencyOf(id, c.LatencyMS, c.Device)
	return o
}

// offers lists the buyer's eligible listings for model id among cands (the hub's ranking), best first for the
// buyer's preference. It fails with model_not_found when the buyer may use none, max_price_exceeded when every
// visible one costs more than maxPrice.
func (s *Server) offers(b buyer, id string, cands []nodes.Candidate) ([]offer, *apierr.Failure) {
	if len(cands) == 0 {
		return nil, apierr.Fail(apierr.ModelNotFound, "%s", noModel(id))
	}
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
	shares := sync.OnceValue(func() store.Shares { return s.sharesWith(b.p.Owner) })
	var visible, out []offer
	for _, c := range cands {
		o := s.offerOf(id, c)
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
		if !o.own && b.p.Shared && c.Protected && shares().Model(c.KeyID, id) { // trusted groups: free, after the buyer's own devices
			o.own, o.shared = true, true
		}
		if !o.own && (!cross || o.listing == nil || o.listing.Visibility != store.VisibilityMarket) {
			continue
		}
		if !o.own && !c.Protected { // a node that reports no owner protections is never offered to other owners
			continue
		}
		if !o.own && s.cfg.Market.RequireSealAlias && !c.SealAlias { // alias.go: it could only be named by its real name
			continue
		}
		o.named = o.own || shares().Device(c.KeyID)
		if !o.own && !s.perBuyerOffer(&o, b, c) { // alias.go: market.requirePerBuyerKeys
			continue
		}
		if !o.own {
			o.quote = s.quoteOf(*o.listing, o.latency)
		}
		visible = append(visible, o)
	}
	if len(visible) == 0 {
		return nil, apierr.Fail(apierr.ModelNotFound, "%s", noModel(id))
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

// shareable reports whether mo may serve another owner's job (through trusted groups or the market): every model that is
// not ownerOnly, as long as the revocation list is current and does not name it.
func (s *Server) shareable(mo protocol.Model) bool {
	if s.revocationsStale(time.Now()) != "" || s.modelRevoked(mo) { // revocations.go: fail closed for other owners
		return false
	}
	return !s.ownerOnly(mo)
}

// ownerOnly reports whether mo is for its owner only: a chat model without positive evidence that it is a signed package.
// The evidence: the node reports the SHA-256 of the signed manifest it loaded, and it equals the manifest of id@version in
// the hub's package store, a chat package. Without it, it is a GGUF file on the owner's disk, an older node, or another
// model under a package's name (docs/LLM.md, "Shared serving"). The digest is the node's claim that it runs the signed
// package, not an attestation: a dishonest node can repeat a digest it read from the store.
func (s *Server) ownerOnly(mo protocol.Model) bool {
	if mo.Task != protocol.TaskChat {
		return false
	}
	if mo.Local || mo.ManifestSHA256 == "" {
		return true
	}
	sum, task := s.storeManifest(mo.ID, mo.Version)
	return sum == "" || task != protocol.TaskChat || subtle.ConstantTimeCompare([]byte(sum), []byte(mo.ManifestSHA256)) != 1
}

// undecided reports whether nobody can say yet who gets mo: a Linux or Mac node calls each chat model local until it is
// loaded, and the package store has a chat package of that id and version. Jobs go to loaded models only, so this counts
// for what the owner reads and may switch on, never for routing.
func (s *Server) undecided(mo protocol.Model) bool {
	if mo.Task != protocol.TaskChat || !mo.Local || mo.State == "loaded" {
		return false
	}
	_, task := s.storeManifest(mo.ID, mo.Version)
	return task == protocol.TaskChat
}

// onlyForOwner is ownerOnly in what the owner reads and may switch on: not before it is decided.
func (s *Server) onlyForOwner(mo protocol.Model) bool { return s.ownerOnly(mo) && !s.undecided(mo) }

// notOffered is why mo, on a device with the operating system os, is not for sale to accounts that do not know the device,
// in words for its owner; "" when it may be. The device must name the signed package it runs by the SHA-256 of its manifest,
// and the package store must have the same one. A Linux or Mac node names it since version 0.3.2, so without a name its
// model is a folder that nobody signed. An Android app that does not name it yet stays on offer until market.requirePackageDigest.
// Like in shareable the digest is the node's claim.
func (s *Server) notOffered(mo protocol.Model, os string) string {
	computer := strings.HasPrefix(os, "Linux ") || strings.HasPrefix(os, "macOS")
	switch {
	case mo.Local, mo.ManifestSHA256 == "" && computer:
		return "Not offered for credits: this model was not loaded from a signed package, or the node is older than version 0.3.2."
	case mo.ManifestSHA256 == "" && (s.cfg.Market.RequirePackageDigest || mo.Task == protocol.TaskChat):
		return "Not offered for credits: the app on this device does not say which signed package it runs."
	case mo.ManifestSHA256 == "":
		return ""
	}
	switch sum, _ := s.storeManifest(mo.ID, mo.Version); sum {
	case mo.ManifestSHA256:
		return ""
	case "":
		return fmt.Sprintf("Not offered for credits: this hub has no package of version %s of this model, so it cannot check what the device runs.", mo.Version)
	}
	return fmt.Sprintf("Not offered for credits: the package on this device is not the one that this hub has as version %s.", mo.Version)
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

// sharesWith is what trusted groups share with account buyer: nothing without groups or when it cannot be read.
func (s *Server) sharesWith(buyer int64) store.Shares {
	if !s.groupsEnabled() {
		return nil
	}
	sh, _ := s.st.SharesFor(buyer)
	return sh
}

func orderOffers(pref string, os []offer) []offer {
	opts := make([]devclass.Option, len(os))
	byNode := map[string]offer{}
	for i, o := range os {
		opts[i] = devclass.Option{Node: o.node, Quote: o.quote, LatencyMS: o.latency, Rank: o.rank}
		byNode[o.node] = o
	}
	out := make([]offer, 0, len(os))
	for _, x := range devclass.Order(pref, opts) {
		out = append(out, byNode[x.Node])
	}
	return out
}

// routeMarket is route() with the marketplace: eligible listings only, credits held around the run.
func (s *Server) routeMarket(ctx context.Context, ri *reqInfo, id, ct string, body []byte) (routed, *apierr.Failure) {
	b := s.buyerOf(ri)
	if s.creditsMode() && ri.sealedTo == "" { // no price lets it onto a priced device: routeCredits asks for a sealed one
		most := credits.Max
		b.maxPrice, b.resting = &most, true
	}
	cands := s.nodes.Candidates(id)
	// Only the node a sealed request is addressed to can open it. (Without a price table, the hold covers every offer.)
	sealed := ri.sealedTo != "" && (s.creditsMode() || !s.marketEnabled())
	if sealed {
		cands = onlyNode(cands, ri.sealedTo)
	}
	os, f := s.offers(b, id, cands)
	if f != nil {
		if sealed && f.Code == apierr.ModelNotFound { // the offers changed since sealedTarget (a freeze, a cap, the link)
			f = apierr.Fail(apierr.JobKeyUnknown, "node %s is not available to this key for model %s now; fetch GET /v1/sealing/keys?model=%s again", ri.shownNode(ri.sealedTo), id, id)
		}
		return routed{}, f
	}
	if ri.sealedTo == "" {
		if os = takeUnsealed(os, b.p.Owner); len(os) == 0 {
			return routed{}, apierr.Fail(apierr.SealingRequired, "the devices with %s take other people's chats only sealed: %s", id, sealingPointer)
		}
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

// takeUnsealed keeps the offers whose node runs an unsealed request of owner.
func takeUnsealed(os []offer, owner int64) []offer {
	return slices.DeleteFunc(os, func(o offer) bool {
		return o.sealedOthers && o.seller != owner && o.modelInfo.Task == protocol.TaskChat
	})
}

// runOffers runs the request on the best free node of os and counts its tokens, also when the run ended midway
// (limits.go). served is the offer that answered or was working when it ended.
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

func hasScope(p *auth.Principal, scope string) bool {
	for _, sc := range p.Scopes {
		if sc == scope {
			return true
		}
	}
	return false
}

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
			if err := jsonobj.DecodeStrict(body, &in); err != nil {
				apierr.Write(w, apierr.BadRequest, "body: "+err.Error())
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
			if err := jsonobj.DecodeStrict(body, &nk); err != nil {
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

// visibleTo reports whether the buyer may use model id on any node (for model listings).
func (s *Server) visibleTo(p *auth.Principal, id string) bool {
	if p.Kind == auth.KindAdmin {
		return true
	}
	return len(s.visibleNodes(p, id, s.nodes.Candidates(id))) > 0
}

// noModelFor is noModel for p; a key that reaches no model at all learns why. Both answers say nothing about id, so a
// model on somebody else's device looks like one that does not exist. Not for use in offers, which this asks (visibleTo).
func (s *Server) noModelFor(p *auth.Principal, id string) string {
	if why := s.whyNoModels(p); why != "" {
		return noModel(id) + ". It can use none now: " + why
	}
	return noModel(id)
}

// whyNoModels says why client key p reaches no model now, from p and its owner's own devices only; "" when it reaches one.
func (s *Server) whyNoModels(p *auth.Principal) string {
	if p.Kind != store.KindClient {
		return ""
	}
	for _, e := range s.nodes.Catalog() {
		if p.Allows(e.Model.ID) && s.visibleTo(p, e.Model.ID) {
			return ""
		}
	}
	why := "none of your own devices is connected"
	if slices.ContainsFunc(s.nodes.Snapshot(), func(n nodes.Info) bool { return n.Online && !n.Pending && s.ownerOfKey(n.KeyID) == p.Owner }) {
		why = "none of your own devices offers a model this key may use now"
	}
	switch {
	case !s.creditsMode():
	case p.Reach == store.ReachMarket:
		why += ", and other accounts' devices offer none to this key now"
	default:
		why += ", and the switch \"May use other accounts' devices\" is off for this key"
		if s.acct.available() {
			why += "; the page Credits of your account turns it on"
		}
	}
	return why
}

// visibleNodes maps the nodes of cands on which p may use model id (its owner's own nodes and enabled market
// listings, whatever the price) to the name p sees (alias.go: another account's device by its alias); nil for the
// admin, who sees every node.
func (s *Server) visibleNodes(p *auth.Principal, id string, cands []nodes.Candidate) map[string]string {
	if p.Kind == auth.KindAdmin {
		return nil
	}
	out := map[string]string{}
	for _, o := range s.visibleOffers(p, id, cands) {
		out[o.node] = s.shownName(o)
	}
	return out
}

// visibleOffers are the offers behind visibleNodes.
func (s *Server) visibleOffers(p *auth.Principal, id string, cands []nodes.Candidate) []offer {
	most := credits.Max // a model that is only too dear or rests for p stays visible: the key list says why it cannot be used
	os, _ := s.offers(buyer{p: p, pref: store.RoutingBalanced, maxPrice: &most, resting: true}, id, cands)
	return os
}

// visibleModel is model id as p may see it: the description from the nodes p may use (describedTo) and the names of
// those nodes, best first, as p sees them (another account's device by its alias); false when there is none. The admin
// sees every node, but the task is the one on the nodes that run the admin's requests, when there are any.
func (s *Server) visibleModel(p *auth.Principal, id string) (protocol.Model, []string, bool) {
	os := s.visibleOffers(p, id, s.nodes.Candidates(id))
	if p.Kind == auth.KindAdmin {
		mo, names, ok := s.nodes.Model(id)
		if len(os) > 0 {
			if own := describedTo(p, os); own.Task != mo.Task {
				mo = own
			}
		}
		return mo, names, ok
	}
	if len(os) == 0 {
		return protocol.Model{}, nil, false
	}
	mo := describedTo(p, os)
	slices.SortFunc(os, func(a, b offer) int { return a.rank - b.rank })
	names := make([]string, len(os))
	for i, o := range os {
		names[i] = s.shownName(o)
	}
	return mo, names, true
}

// describedTo is the model of os, which are not empty, as the best node reports it. Another account's node that reports
// another task than p's own node, or without one than the first of os, does not count.
func describedTo(p *auth.Principal, os []offer) protocol.Model {
	best := os[max(0, slices.IndexFunc(os, func(o offer) bool { return o.seller == p.Owner }))]
	for _, o := range os {
		if o.rank < best.rank && o.modelInfo.Task == best.modelInfo.Task {
			best = o
		}
	}
	return best.modelInfo
}

// visibleModels yields what visibleModel says of each model in p's scope, by id; of one model only when only is its id.
func (s *Server) visibleModels(p *auth.Principal, only string) iter.Seq2[protocol.Model, []string] {
	return func(yield func(protocol.Model, []string) bool) {
		ids := []string{only}
		if only == "" {
			ids = nil
			for _, e := range s.nodes.Catalog() {
				ids = append(ids, e.Model.ID)
			}
		}
		for _, id := range ids {
			if !p.Allows(id) {
				continue
			}
			if mo, names, ok := s.visibleModel(p, id); ok && !yield(mo, names) {
				return
			}
		}
	}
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
// listing of a model that is for sale to p.
func (s *Server) nodeModelVisible(p *auth.Principal, node string, owner int64, mo protocol.Model, listings map[string]store.Listing) bool {
	id := mo.ID
	if p.Kind == auth.KindAdmin { // the operator sees every node (management view); routing is limited in offers()
		return true
	}
	l, listed := listings[node+"\x00"+id]
	if owner == p.Owner {
		return !listed || l.Owner != owner || l.Enabled // a paused listing hides it from its owner too
	}
	if !s.crossOwner(p) || !listed || l.Owner != owner || !l.Enabled || l.Visibility != store.VisibilityMarket || !s.shareable(mo) {
		return false
	}
	if !s.creditsMode() {
		return true
	}
	if dev, ok := s.nodes.Device(node); ok && s.notOffered(mo, dev.OS) == "" {
		return true
	}
	key, _, err := s.st.NodeKeyByName(node)
	return err == nil && s.knowsDevice(p.Owner, key)
}
