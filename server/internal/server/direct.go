// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/nodes"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/ticket"
)

// Direct connections (docs/DIRECT.md): POST /v1/route hands a client signed tickets for nearby nodes, nodes report
// what they served (directUsage), and the admin can rotate the ticket key.

// retiredGrace is how long a retired ticket key stays in the welcome's ticketKeys (tickets live 60 s + skew).
const retiredGrace = 10 * time.Minute

type ticketIssuer struct {
	mu     sync.RWMutex
	active ed25519.PrivateKey
	kid    string
	keys   []protocol.TicketKey // active first
}

// loadTicketKeys (re)reads the ticket keys, creating the first one when there is none.
func (s *Server) loadTicketKeys() error {
	if err := s.st.EnsureTicketKey(); err != nil {
		return err
	}
	ks, err := s.st.TicketKeys(time.Now().Add(-retiredGrace))
	if err != nil {
		return err
	}
	if len(ks) == 0 || ks[0].RetiredAt != nil {
		return fmt.Errorf("no active ticket key")
	}
	pub := make([]protocol.TicketKey, len(ks))
	for i, k := range ks {
		pub[i] = protocol.TicketKey{KeyID: k.KeyID, PublicKey: base64.StdEncoding.EncodeToString(k.Public())}
	}
	s.tickets.mu.Lock()
	s.tickets.active, s.tickets.kid, s.tickets.keys = ks[0].Private, ks[0].KeyID, pub
	s.tickets.mu.Unlock()
	return nil
}

// ticketKeys is what the welcome carries: nil when direct connections are off or no key could be loaded.
func (s *Server) ticketKeys() []protocol.TicketKey {
	if !s.cfg.Direct.Enabled {
		return nil
	}
	s.tickets.mu.RLock()
	defer s.tickets.mu.RUnlock()
	return append([]protocol.TicketKey(nil), s.tickets.keys...)
}

func (s *Server) signer() (ed25519.PrivateKey, string) {
	s.tickets.mu.RLock()
	defer s.tickets.mu.RUnlock()
	return s.tickets.active, s.tickets.kid
}

// rotateTicketKey replaces the active key and tells connected nodes; it returns how many were told.
func (s *Server) rotateTicketKey() (int, error) {
	if err := s.st.RotateTicketKey(); err != nil {
		return 0, err
	}
	if err := s.loadTicketKeys(); err != nil {
		return 0, err
	}
	keys := s.ticketKeys()
	if len(keys) == 0 {
		return 0, nil
	}
	frame, _ := json.Marshal(protocol.Tickets{Type: protocol.TypeTickets, Tickets: &keys[0], TicketKeys: keys})
	n := s.nodes.Broadcast(s.ctx, frame)
	slog.Info("ticket key rotated", "keyId", keys[0].KeyID, "nodesNotified", n)
	return n, nil
}

func (s *Server) ticketKeysJSON() map[string]any {
	keys := s.ticketKeys()
	o := map[string]any{"enabled": s.cfg.Direct.Enabled && len(keys) > 0, "ticketKeys": keys}
	if len(keys) > 0 {
		o["tickets"] = keys[0]
	}
	return o
}

// adminTickets is GET /v1/admin/tickets and POST /v1/admin/tickets/rotate.
func (s *Server) adminTickets(w http.ResponseWriter, r *http.Request, rest string) {
	switch rest {
	case "":
		if r.Method != http.MethodGet {
			notAllowed(w, "GET", false)
			return
		}
		writeJSON(w, 200, s.ticketKeysJSON())
	case "/rotate":
		if r.Method != http.MethodPost {
			notAllowed(w, "POST", false)
			return
		}
		n, err := s.rotateTicketKey()
		if err != nil {
			slog.Error("ticket key rotation failed", "err", err)
			apierr.Write(w, apierr.Internal, "rotation failed")
			return
		}
		o := s.ticketKeysJSON()
		o["nodesNotified"] = n
		writeJSON(w, 200, o)
	default:
		apierr.Write(w, apierr.NotFound, "unknown endpoint "+trunc(r.URL.Path, 80))
	}
}

type routeRequest struct {
	Model      string         `json:"model"`
	Version    string         `json:"version"`
	Preference string         `json:"preference"` // cheapest | fastest | balanced (default: the key's)
	MaxPrice   *credits.Micro `json:"maxPrice"`   // credits per request (default: X-Max-Price, then the key's)
	Client     struct {
		Addrs   []string `json:"addrs"`
		Subnets []string `json:"subnets"`
	} `json:"client"`
}

// Match reasons of a direct candidate.
const (
	matchSubnet = "subnet"
	matchSite   = "site"
)

// Why a route answer has no direct candidates ("directUnavailable", docs/DIRECT.md §3).
const (
	directNoNodeNear = "no_node_near"         // no eligible node advertising direct on this client's site / subnet
	directQuota      = "quota_reserved"       // the key's rate limit / quota headroom is taken by requests and reserved ticket uses
	directCredits    = "insufficient_credits" // the wallet's available balance cannot cover one use of any priced ticket
	directDisabled   = "disabled"             // direct.enabled is off (or the hub has no ticket key)
)

// sameSite compares the public address a node's hub connection came from with the client's. exact: the same
// address (one NAT, so the same site). link: both IPv6 in the same /64. A shared /64 alone is NOT proof of
// proximity (some hosting, hotel and carrier networks put many customers on one /64), so directMatch only
// accepts it together with a subnet match: a client address inside a subnet the node itself advertised.
func sameSite(nodeIP, clientIP netip.Addr) (exact, link bool) {
	if !nodeIP.IsValid() || !clientIP.IsValid() {
		return false, false
	}
	if nodeIP == clientIP {
		return true, false
	}
	if !nodeIP.Is6() || !clientIP.Is6() || nodeIP.Is4In6() || clientIP.Is4In6() {
		return false, false
	}
	a, _ := nodeIP.Prefix(64)
	b, _ := clientIP.Prefix(64)
	return false, a == b
}

func parseAddr(s string) (netip.Addr, bool) {
	a, err := netip.ParseAddr(strings.TrimSpace(s))
	if err != nil {
		return netip.Addr{}, false
	}
	return a.Unmap().WithZone(""), true
}

// directMatch says why a node is near the client ("" = it is not) and which of its endpoints to offer.
//
// Only the client's asserted addresses inside a NODE-advertised subnet count as a subnet match (client-asserted
// subnets never select a node). Unless crossSite is allowed, the client's public IP must also equal the node's
// last-seen public IP, so a client elsewhere cannot learn LAN endpoints by claiming LAN addresses. Offered
// endpoints are the node's IP-literal endpoints inside the subnet(s) that contain a client address (subnet
// match), or inside any of the node's advertised subnets (same-site match); host-name endpoints are never offered.
func directMatch(dn nodes.DirectNode, addrs []netip.Addr, clientIP netip.Addr, crossSite bool) (string, []bool) {
	nip, _ := parseAddr(dn.RemoteIP)
	site, link := sameSite(nip, clientIP)
	var shared []netip.Prefix
	for _, p := range dn.Subnets {
		for _, a := range addrs {
			if p.Contains(a) {
				shared = append(shared, p)
				break
			}
		}
	}
	match, within := "", shared
	switch {
	case len(shared) > 0 && (site || link || crossSite):
		match = matchSubnet
	case site:
		match, within = matchSite, dn.Subnets
	default:
		return "", nil
	}
	near := make([]bool, len(dn.Direct.Endpoints))
	found := false
	for i, h := range dn.Hosts {
		for _, p := range within {
			if h.IsValid() && p.Contains(h) {
				near[i], found = true, true
			}
		}
	}
	if !found {
		return "", nil
	}
	return match, near
}

// routeAPI is POST /v1/route.
func (s *Server) routeAPI(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	if r.Method != http.MethodPost {
		notAllowed(w, "POST", false)
		return
	}
	if p.Kind != store.KindClient {
		apierr.Write(w, apierr.Forbidden, "tickets are issued to client keys only")
		return
	}
	ri := info(r)
	body, ok := readBody(w, r, 64<<10, apierr.Write)
	if !ok {
		return
	}
	var req routeRequest
	if err := json.NewDecoder(bytes.NewReader(body)).Decode(&req); err != nil {
		apierr.Write(w, apierr.BadRequest, "body must be {\"model\",\"version\"?,\"client\":{\"addrs\",\"subnets\"}}")
		return
	}
	if !nodes.ModelID.MatchString(req.Model) || len(req.Version) > 64 {
		apierr.Write(w, apierr.BadRequest, "model: a model id is required")
		return
	}
	if req.Preference != "" {
		if !store.ValidRouting(req.Preference) {
			apierr.Write(w, apierr.BadRequest, `preference: "cheapest", "fastest" or "balanced"`)
			return
		}
		ri.pref = req.Preference
	}
	if req.MaxPrice != nil {
		if *req.MaxPrice < 0 {
			apierr.Write(w, apierr.BadRequest, "maxPrice: 0 or more credits")
			return
		}
		ri.maxPrice = req.MaxPrice
	}
	if len(req.Client.Addrs) > 16 || len(req.Client.Subnets) > 16 {
		apierr.Write(w, apierr.BadRequest, "client: at most 16 addrs and 16 subnets")
		return
	}
	var addrs []netip.Addr
	for i, a := range req.Client.Addrs {
		ad, ok := parseAddr(a)
		if !ok {
			apierr.Write(w, apierr.BadRequest, fmt.Sprintf("client.addrs[%d]: not an IP address", i))
			return
		}
		addrs = append(addrs, ad)
	}
	// client.subnets are validated but never select a node (a client could claim any network).
	for i, sn := range req.Client.Subnets {
		pf, err := netip.ParsePrefix(strings.TrimSpace(sn))
		if err != nil {
			apierr.Write(w, apierr.BadRequest, fmt.Sprintf("client.subnets[%d]: not a CIDR prefix", i))
			return
		}
		pf = pf.Masked()
		if (pf.Addr().Is4() && pf.Bits() < 16) || (pf.Addr().Is6() && pf.Bits() < 48) {
			apierr.Write(w, apierr.BadRequest, fmt.Sprintf("client.subnets[%d]: too wide (IPv4 /16, IPv6 /48 at most)", i))
			return
		}
	}
	id := req.Model
	ri.model = id
	var mo protocol.Model
	if p.Allows(id) {
		if req.Version != "" {
			mo, ok = s.nodes.HasVersion(id, req.Version)
		} else {
			mo, _, ok = s.nodes.Model(id)
		}
	} else {
		ok = false
	}
	if !ok {
		apierr.Write(w, apierr.ModelNotFound, fmt.Sprintf("no model %q available to this token", id))
		return
	}

	// The marketplace view: only listings this key may use, within its maxPrice, in its preference order.
	b := s.buyerOf(ri)
	offers, code, msg := s.offers(b, id, s.nodes.Candidates(id))
	if code != nil {
		apierr.Write(w, *code, msg)
		return
	}
	offers, avail, code, msg := s.affordable(b, offers)
	if code != nil {
		apierr.Write(w, *code, msg)
		return
	}
	// Budgets (budget.go): priced offers beyond what the key's and team's caps leave are dropped, and the priced
	// tickets share the remaining budget like the balance (each ticket's hold, price × uses, is checked again
	// against the caps when it is reserved).
	offers, left, limited, code, msg, retry := s.withinBudget(b, offers)
	if code != nil {
		if retry > 0 {
			apierr.RetryAfter(w, retry)
		}
		apierr.Write(w, *code, msg)
		return
	}
	if limited {
		avail = min(avail, left)
	}
	byNode := map[string]offer{}
	for _, o := range offers {
		byNode[o.node] = o
	}
	candidates := []map[string]any{}
	reusable := false
	unavailable, retryAfter := directDisabled, time.Duration(0)
	if priv, kid := s.signer(); s.cfg.Direct.Enabled && priv != nil {
		unavailable = directNoNodeNear
		clientIP, _ := parseAddr(ri.ip)
		type ranked struct {
			dn    nodes.DirectNode
			o     offer
			match string
			near  []bool
		}
		var rs []ranked
		for _, dn := range s.nodes.DirectNodes(id, req.Version) {
			o, eligible := byNode[dn.Name]
			if !eligible || o.shared { // devices shared in trusted groups are relay only (docs/GROUPS.md): no LAN
				continue // address or client IP exchanged, and nothing outlives the share
			}
			if o.tier == tierPriced { // credits mode: a priced request goes through the relay, which sees its size class
				continue
			}
			if m, near := directMatch(dn, addrs, clientIP, s.cfg.Direct.AllowCrossSite); m != "" {
				if p.Local && !keepPrivate(dn, near) { // local only: private LAN endpoints only (local.go)
					continue
				}
				rs = append(rs, ranked{dn, o, m, near})
			}
		}
		// Subnet matches before site matches, then the buyer's preference.
		sort.SliceStable(rs, func(i, j int) bool { return rs[i].match == matchSubnet && rs[j].match != matchSubnet })
		opts := make([]offer, len(rs))
		pos := map[string]ranked{}
		for i, x := range rs {
			x.o.rank = i
			opts[i], pos[x.dn.Name] = x.o, x
		}
		ordered := orderOffers(b.pref, opts)
		rs = rs[:0]
		for _, o := range ordered {
			rs = append(rs, pos[o.node])
		}
		if len(rs) > s.cfg.Direct.MaxNodes {
			rs = rs[:s.cfg.Direct.MaxNodes]
		}
		// A ticket is good for up to direct.ticketUses requests within its lifetime, bounded by what the key's rate
		// limit and daily quota leave (the route call itself was one request), shared evenly among the call's
		// tickets and RESERVED at once, so concurrent route calls cannot hand out more uses than the limits allow;
		// for priced listings also by the credits it can reserve (the available balance is shared among the priced
		// tickets). Reserved uses count as requests until the node reports them or the ticket expires.
		now := time.Now()
		exp := now.Add(ticket.Lifetime)
		jtis := make([]string, len(rs))
		for i := range rs {
			jtis[i] = ticket.NewJTI()
		}
		uses := s.auth.ReserveUses(p, s.cfg.Direct.TicketUses, jtis, exp.Add(ticket.Skew))
		switch {
		case len(rs) > 0 && uses < 1:
			unavailable, retryAfter = directQuota, s.auth.RetryAfter(p)
		case len(rs) > 0:
			unavailable = "" // set again below if credits drop every ticket
		}
		priced := 0
		for _, x := range rs {
			if x.o.quote > 0 {
				priced++
			}
		}
		var issued []store.IssuedTicket
		var direct []map[string]any
		for xi, x := range rs {
			n := uses
			if x.o.quote > 0 && n > 0 {
				n = min(n, int(avail/credits.Micro(priced)/x.o.quote))
			}
			s.auth.SetUses(p, jtis[xi], n) // fewer uses (credits) or none: release the rest now
			if n < 1 {
				if uses > 0 {
					unavailable = directCredits
				}
				continue
			}
			pl := ticket.Payload{V: ticket.Version, Kid: kid, Sub: strconv.FormatInt(p.KeyID, 10), Cn: p.Name, Node: x.dn.Name,
				Model: id, Ver: x.dn.Model.Version, Jti: jtis[xi], Iat: now.Unix(), Exp: exp.Unix()}
			if n > 1 {
				pl.Uses = n
			}
			var listing int64
			if x.o.quote > 0 {
				listing = x.o.listing.ID
				pl.Price, pl.Listing = int64(x.o.quote), listing
				l := x.o.listing
				_, err := s.st.Reserve(store.HoldRequest{Ref: "t:" + pl.Jti, Buyer: b.p.Owner, KeyID: p.KeyID, KeyName: p.Name, Model: id,
					Source: store.HoldDirect, Amount: x.o.quote * credits.Micro(n), Unit: x.o.quote, Uses: n, FeeBps: s.feeBps(),
					ExpiresAt: exp.Add(s.holdGrace()), Seller: x.o.seller, Node: x.dn.Name,
					Listing: l.ID, BasePrice: l.Price, PerSec: l.PerSecond})
				if err != nil {
					if errors.Is(err, store.ErrInsufficient) || errors.Is(err, store.ErrBudgetExceeded) { // budget: a race with withinBudget
						unavailable = directCredits
					} else {
						slog.Error("reserving credits for a ticket failed", "err", err)
					}
					s.auth.SetUses(p, pl.Jti, 0)
					continue
				}
			}
			// A priced ticket gets a fresh receipt key pair: the public key goes into the signed ticket (rpk), the
			// private seed only to the client, which signs each use with it (X-Use-Receipt); the hub keeps no copy.
			receiptKey := ""
			if pl.Price > 0 {
				rpk, seed, err := ticket.NewReceiptKey()
				if err != nil {
					s.auth.SetUses(p, pl.Jti, 0)
					_, _ = s.st.Refund("t:"+pl.Jti, "not issued")
					continue
				}
				pl.Rpk, receiptKey = rpk, seed
			}
			tok, err := ticket.Sign(priv, pl)
			if err != nil {
				s.auth.SetUses(p, pl.Jti, 0)
				if pl.Price > 0 {
					_, _ = s.st.Refund("t:"+pl.Jti, "not issued")
				}
				continue
			}
			issued = append(issued, store.IssuedTicket{Jti: pl.Jti, KeyID: p.KeyID, KeyName: p.Name, Node: x.dn.Name, Model: id,
				Version: pl.Ver, IssuedAt: time.Unix(pl.Iat, 0), ExpiresAt: time.Unix(pl.Exp, 0), Price: pl.Price, Listing: listing, Uses: n,
				Rpk: pl.Rpk})
			for i := range x.dn.Direct.Endpoints {
				if !x.near[i] {
					continue
				}
				c := map[string]any{"type": "direct", "node": x.dn.Name, "url": x.dn.Direct.Endpoints[i],
					"certSha256": x.dn.Direct.CertSha256, "ticket": tok, "expiresAt": time.Unix(pl.Exp, 0).UTC().Format(time.RFC3339),
					"match": x.match, "price": x.o.priceJSON(), "path": directPath(x.dn, i)}
				if n > 1 {
					c["uses"], reusable = n, true
				}
				if receiptKey != "" {
					c["receiptKey"] = receiptKey
				}
				if jk := s.nodes.JobKey(x.dn.Name); jk != nil { // E2E sealing (docs/E2E.md §5)
					c["jobKey"] = jk
				}
				direct = append(direct, c)
			}
		}
		if err := s.st.RecordTickets(issued); err != nil {
			// Without the record the usage could not be accounted: offer the relay only.
			slog.Error("recording tickets failed; answering relay only", "err", err)
			for _, t := range issued {
				s.auth.SetUses(p, t.Jti, 0)
				if t.Price > 0 {
					_, _ = s.st.Refund("t:"+t.Jti, "not issued")
				}
			}
			reusable = false
		} else if len(issued) > 0 {
			candidates = append(candidates, direct...)
			ri.source, ri.tickets = store.SourceTicket, len(issued)
			s.metrics.Tickets(id, len(issued))
		}
	}
	hasDirect := len(candidates) > 0
	relay := offers
	if p.Local { // local only: the relay only when the client is on the LAN and a node is linked over the LAN
		relay, _, _ = localRelayOffers(ri, id, offers)
	}
	if len(relay) > 0 {
		price := relay[0].priceJSON()
		if s.creditsMode() {
			price = creditPriceJSON(relay[0], "", "")
		}
		c := map[string]any{"type": "relay", "url": s.hubBase(r) + "/v1/models/" + id + "/run", "price": price,
			"path": nodes.RunPath(ri.lan, relay[0].lan)}
		if s.cfg.Hosted { // hosted.go: the relay takes sealed bodies only
			c["sealedOnly"] = true
		}
		candidates = append(candidates, c)
	}
	if len(candidates) == 0 { // a local-only key with neither a LAN endpoint nor a local relay
		ri.missing = append(ri.missing, "direct-lan")
		writePathHeaders(w, ri)
		apierr.Write(w, apierr.NotLocal, "this key is local only: no node serving "+id+" has a direct LAN endpoint near this client, and the relay is not local ("+
			strings.Join(ri.missing[:len(ri.missing)-1], ", ")+" missing); "+localHint)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	ans := map[string]any{"model": map[string]string{"id": id, "version": mo.Version}, "candidates": candidates}
	if reusable {
		ans["reusable"] = true
	}
	if !hasDirect && unavailable != "" {
		ans["directUnavailable"] = unavailable
		if unavailable == directCredits {
			retryAfter = s.creditsRetryAfter(b.p.Owner)
		}
		if retryAfter > 0 && (unavailable == directQuota || unavailable == directCredits) {
			ans["directRetryAfter"] = int((retryAfter + time.Second - 1) / time.Second)
		}
	}
	writeJSON(w, 200, ans)
}

var jtiSyntax = regexp.MustCompile(`^[0-9a-f]{32}$`)

// usageTime reads a directUsage "at": unix seconds (or milliseconds), or an RFC 3339 string.
func usageTime(raw json.RawMessage) (time.Time, bool) {
	if len(raw) == 0 {
		return time.Time{}, false
	}
	var n float64
	if json.Unmarshal(raw, &n) == nil && n > 0 {
		if n > 1e12 {
			return time.UnixMilli(int64(n)), true
		}
		return time.Unix(int64(n), 0), true
	}
	var str string
	if json.Unmarshal(raw, &str) == nil {
		if t, err := time.Parse(time.RFC3339Nano, str); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// ingestDirectUsage records the requests a node served for tickets: each (jti, seq) at most once and only within
// the ticket's uses. Every recorded use counts one request against the key's rate limit and daily quota, and a
// priced ticket's use settles at the agreed price (2xx) or costs nothing (failure); unused reservations come back
// when the ticket's hold expires.
func (s *Server) ingestDirectUsage(n *nodes.Node, u protocol.DirectUsage) {
	now := time.Now()
	ok, skipped, unverified := 0, 0, 0
	for _, it := range u.Items {
		if !jtiSyntax.MatchString(it.Jti) || !nodes.ModelID.MatchString(it.Model) || it.Status < 100 || it.Status > 599 || it.Seq < 0 || it.Seq > ticket.MaxUses {
			skipped++
			continue
		}
		seq := max(it.Seq, 1)
		t, err := s.st.ClaimUse(it.Jti, n.Name, it.Model, seq, now)
		if err != nil {
			skipped++
			continue
		}
		if it.Sub != "" && it.Sub != strconv.FormatInt(t.KeyID, 10) {
			slog.Warn("directUsage sub does not match the ticket; using the ticket's key", "node", n.Name, "jti", it.Jti)
		}
		at, valid := usageTime(it.At)
		if !valid || at.After(now) {
			at = now
		}
		if early := t.IssuedAt.Add(-ticket.Skew); at.Before(early) {
			at = early
		}
		ms := min(max(it.MS, 0), int64(time.Hour/time.Millisecond))
		size, sizeOut := max(it.Bytes, 0), max(it.BytesOut, 0)
		owner := s.ownerOfKey(t.KeyID)
		ip := "direct"
		if a, okIP := parseAddr(it.IP); okIP {
			ip = a.String()
		}
		path := directPathOfIP(it.IP) // the node saw the client at this address
		// A paid use counts only with the buyer's receipt over (jti, seq, body): a node cannot invent uses. Free
		// (same-owner) uses need none.
		if t.Price > 0 && !receiptValid(t, seq, it) {
			s.st.Record(store.Entry{Time: at.UTC(), Key: t.KeyName, IP: ip, Method: http.MethodPost, Endpoint: "/v1/models/" + t.Model + "/run",
				Model: t.Model, Node: n.Name, Status: it.Status, MS: ms, BytesIn: size, BytesOut: sizeOut, RequestID: it.Jti, Source: store.SourceUnverified, Path: path, Owner: owner})
			s.metrics.Unverified(n.Name, t.Model)
			if kp := s.auth.PrincipalOf(t.KeyID); kp != nil {
				s.auth.Release(kp, t.Jti) // reported: no longer reserved, and not counted
			}
			if _, err := s.st.CaptureUse("t:"+t.Jti, seq, 0, false); errors.Is(err, store.ErrNotHeld) {
				s.settleLateUse(t, "t:"+t.Jti, seq, 0, false)
			} else if err != nil {
				slog.Warn("recording an unverified use failed", "jti", t.Jti, "seq", seq, "err", err)
			}
			unverified++
			continue
		}
		s.st.Record(store.Entry{Time: at.UTC(), Key: t.KeyName, IP: ip, Method: http.MethodPost, Endpoint: "/v1/models/" + t.Model + "/run",
			Model: t.Model, Node: n.Name, Status: it.Status, MS: ms, BytesIn: size, BytesOut: sizeOut, RequestID: it.Jti, Source: store.SourceDirect, Path: path, Owner: owner})
		s.metrics.Direct(n.Name, t.Model, it.Status, time.Duration(ms)*time.Millisecond)
		if kp := s.auth.PrincipalOf(t.KeyID); kp != nil {
			s.auth.UseReported(kp, t.Jti)
			if it.Usage.Valid() { // tokens count, bounded, against the key's and team's token limits (budget.go)
				s.auth.RecordTokens(kp, s.tokensToCount(kp, s.ownerOfKey(n.KeyID), it.Usage))
				s.metrics.Tokens(n.Name, it.Usage)
			}
		}
		if t.Price > 0 {
			s.settleDirectUse(t, seq, it.Status, time.Duration(ms)*time.Millisecond)
		}
		ok++
	}
	if unverified > 0 {
		slog.Warn("directUsage: paid uses without a valid buyer receipt (not charged)", "node", n.Name, "uses", unverified)
	}
	slog.Info("directUsage ingested", "node", n.Name, "recorded", ok, "skipped", skipped, "unverified", unverified)
}

// receiptValid checks a use's receipt against the ticket's receipt public key.
func receiptValid(t store.IssuedTicket, seq int, it protocol.DirectUsageItem) bool {
	return t.Rpk != "" && ticket.VerifyReceipt(t.Rpk, t.Jti, seq, it.BodySha256, it.Receipt)
}

// settleDirectUse charges one reported use of a priced ticket.
func (s *Server) settleDirectUse(t store.IssuedTicket, seq, status int, d time.Duration) {
	ref := "t:" + t.Jti
	h, err := s.st.HoldByRef(ref)
	if err != nil {
		return
	}
	var amount credits.Micro
	if status >= 200 && status < 300 {
		amount = chargeOf(h.BasePrice, h.PerSec, d, h.Unit)
	}
	h2, err := s.st.CaptureUse(ref, seq, amount, true)
	switch {
	case err == nil:
		s.metrics.Charged(t.Model, h2.Captured-h.Captured)
	case errors.Is(err, store.ErrNotHeld):
		s.settleLateUse(t, ref, seq, amount, true)
	case errors.Is(err, store.ErrDuplicate):
	default:
		slog.Warn("settling a direct use failed", "jti", t.Jti, "seq", seq, "err", err)
	}
}

// settleLateUse settles a use reported after its ticket's hold was closed (expiry + market.holdGraceSeconds): the
// use is recorded on the hold and, when its receipt verified and it succeeded, charged afresh if the buyer's wallet
// still covers it; otherwise it stays unpaid.
func (s *Server) settleLateUse(t store.IssuedTicket, ref string, seq int, amount credits.Micro, verified bool) {
	charged, err := s.st.CaptureLateUse(ref, seq, amount, verified)
	switch {
	case err == nil && charged > 0:
		s.metrics.Charged(t.Model, charged)
		slog.Info("late direct use charged afresh", "jti", t.Jti, "seq", seq, "credits", charged)
	case err == nil, errors.Is(err, store.ErrDuplicate):
	case errors.Is(err, store.ErrInsufficient):
		slog.Warn("late direct use not charged: the buyer's wallet does not cover it", "jti", t.Jti, "seq", seq)
	case errors.Is(err, store.ErrBudgetExceeded):
		slog.Warn("late direct use not charged: the key's or team's budget does not cover it", "jti", t.Jti, "seq", seq, "err", err)
	default:
		slog.Warn("settling a late direct use failed", "jti", t.Jti, "seq", seq, "err", err)
	}
}

// creditsRetryAfter is how long until the earliest open direct hold of owner releases its unused rest (0: none).
func (s *Server) creditsRetryAfter(owner int64) time.Duration {
	hs, err := s.st.OpenHolds(owner, 1000)
	if err != nil {
		return 0
	}
	var best time.Duration
	now := time.Now()
	for _, h := range hs {
		if d := h.ExpiresAt.Sub(now); h.Source == store.HoldDirect && d > 0 && (best == 0 || d < best) {
			best = d
		}
	}
	return best
}

// holdGrace is how long after its ticket expires a direct hold keeps the unused rest reserved.
func (s *Server) holdGrace() time.Duration {
	return time.Duration(max(s.cfg.Market.HoldGraceSeconds, 1)) * time.Second
}

// pruneTickets drops issued-ticket records older than two days (usage arriving later is ignored), and applies
// the credits ledger's pair-detail retention.
func (s *Server) pruneTickets(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		if n, err := s.st.PruneTickets(time.Now().Add(-48 * time.Hour)); err == nil && n > 0 {
			slog.Info("issued tickets pruned", "rows", n)
		}
		s.pruneCreditDetail(time.Now()) // credits_ledger.go
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
