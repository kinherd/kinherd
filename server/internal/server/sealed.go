// SPDX-License-Identifier: Apache-2.0

package server

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/jsonobj"
	"kinherd.dev/hub/server/internal/nodes"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/sealing"
)

// End-to-end sealing (docs/E2E.md): the hub routes sealed bodies by the envelope's job key id and forwards them
// unmodified. It never opens them, never sniffs them and never logs them.

// runSealed is runModel for a body with Content-Type application/aigw-sealed.
func (s *Server) runSealed(w http.ResponseWriter, r *http.Request, p *auth.Principal, id string, legacy bool) {
	ri := info(r)
	if retry, ok := s.sealedLimit.allow(fmt.Sprintf("k:%d", p.KeyID), s.cfg.Sealing.RatePerSec, time.Now()); !ok { // bounds what one key can push into nodes' replay caches
		apierr.RetryAfter(w, retry)
		apierr.Write(w, apierr.RateLimited, fmt.Sprintf("at most %d sealed requests per second per key", s.cfg.Sealing.RatePerSec))
		return
	}
	if legacy {
		apierr.Write(w, apierr.UnsupportedMediaType, "sealed bodies are accepted on POST /v1/models/{id}/run only")
		return
	}
	// A chat model takes a sealed OpenAI chat completion body (inner content type application/json) in one piece: the
	// node opens it, runs it without streaming and seals the chat.completion answer (docs/E2E.md §6, "Sealed chat").
	// Streaming sealed chat (per-chunk sealing) is future work; the OpenAI-compatible routes keep refusing sealed bodies.
	chat := false
	if mo, _, ok := s.nodes.Model(id); ok && mo.Task == protocol.TaskChat {
		chat = true
		ri.timeout = time.Duration(s.cfg.OpenAI.ChatTimeoutSec) * time.Second
	}
	body, ok := readBody(w, r, s.maxBody(), apierr.Write)
	if !ok {
		return
	}
	h, err := sealing.ParseHeader(body)
	if err != nil || h.Kind != sealing.KindRequest || len(body) < sealing.MinRequest {
		apierr.Write(w, apierr.SealedInvalid, "body is not a sealed request envelope (docs/E2E.md §3)")
		return
	}
	ri.class, ri.sealedRun = credits.ClassOf(len(body)), true
	to, found := s.sealedTarget(ri, id, h.KeyID())
	target := to.node
	if !found {
		apierr.Write(w, apierr.JobKeyUnknown, fmt.Sprintf("no node available to this key holds job key %s for model %s; fetch GET /v1/sealing/keys?model=%s again", h.KeyID(), id, id))
		return
	}
	ri.sealedTo = target
	s.noteShown(ri, []offer{to}) // another account's device is named by its alias in every answer (alias.go)
	if mo, _, ok := s.nodes.Model(id); ok && (chat || strings.HasPrefix(mo.Task, "text")) {
		// Tokens apply but the hub cannot read the body: a run counts at least the floor, whatever the node reports
		// (none, or 0/0), and a run that fails midway counts the floor as its estimate.
		floor := int64(s.cfg.OpenAI.MinChatTokens)
		ri.tokenFloor = floor
		ri.estimate = func(*jsonobj.Object) *protocol.Usage { return &protocol.Usage{InputTokens: floor} }
	}
	if retry, ok := s.sealedLimit.allow("n:"+target, s.cfg.Sealing.NodeRatePerSec, time.Now()); !ok {
		// all keys together: what a node's replay cache can take (each request holds a slot for 10 min)
		apierr.RetryAfter(w, retry)
		apierr.Write(w, apierr.Busy, fmt.Sprintf("node %s takes at most %d sealed requests per second", ri.shownNode(target), s.cfg.Sealing.NodeRatePerSec))
		return
	}
	// the node opens the request with the one name this buyer was given for it (alias.go), never the other: a node
	// that tried both would confirm a guessed real name for free
	bind := protocol.BindName
	if s.bindingName(to) != to.node {
		bind = protocol.BindAlias
	}
	ctx := nodes.WithSealBind(r.Context(), bind)
	if to.pseudo != "" { // per-buyer keys: the node opens it with this buyer's keys, bound to this buyer's alias
		ctx = nodes.WithSealBuyer(ctx, to.pseudo, s.offerAlias(to))
	}
	answerAfter(w, cmp.Or(ri.timeout, s.requestTime()))
	out, f := s.route(ctx, ri, id, sealing.ContentType, body)
	answer(w, ri, out, f)
}

// sealedTarget is the offer of the node whose current or previous proven job key has this kid (one node holds a kid at
// a time); false when there is none or this key may not use the node.
func (s *Server) sealedTarget(ri *reqInfo, id, kid string) (offer, bool) {
	os, f := s.offers(s.buyerOf(ri), id, onlyNode(s.nodes.Candidates(id), s.nodes.NodeOfKid(kid)))
	if f != nil {
		return offer{}, false
	}
	o := os[0]
	if o.pseudo != "" { // per-buyer keys: only this buyer's bundle routes to the device, never its own job key
		return o, s.nodes.HoldsBuyerJobKey(o.node, o.pseudo, kid)
	}
	return o, s.nodes.HoldsJobKey(o.node, kid)
}

// onlyNode is the candidate called node, or none.
func onlyNode(cs []nodes.Candidate, node string) []nodes.Candidate {
	for i, c := range cs {
		if c.Name == node {
			return cs[i : i+1]
		}
	}
	return nil
}

// featureSealedChat (hello "features"): the node answers sealed chats (docs/E2E.md §6, "Sealed chat").
const featureSealedChat = "sealed-chat"

// refuseSealedChat are the connected nodes that answer every sealed chat with 415: kinherd-node, up to version 0.3.8.
// It is known by the system in its hello. The Android app answers sealed chats without announcing it, so any other
// node without the feature counts as able to.
func (s *Server) refuseSealedChat() map[string]bool {
	out := map[string]bool{}
	for _, n := range s.nodes.WSNodes() {
		os := n.Device.OS
		if (strings.HasPrefix(os, "Linux ") || strings.HasPrefix(os, "macOS")) && !n.HasFeature(featureSealedChat) {
			out[n.Name] = true
		}
	}
	return out
}

// takesSealed reports whether the device of o takes sealed requests for its model; refuse is refuseSealedChat.
func (s *Server) takesSealed(o offer, refuse map[string]bool) bool {
	return s.nodes.JobKey(o.node) != nil && !(o.modelInfo.Task == protocol.TaskChat && refuse[o.node])
}

// offerJobKeys is, for each offer, the bundle its buyer seals to (nil when none): the node's own job key, or for an
// offer with a buyer pseudonym the node's per-buyer bundle, asked for in parallel when not cached, all within one
// market.perBuyerTimeoutMs (a node that does not answer in time is left out, never shown with its own key). A node
// that refuses sealed chats has none for a chat model.
func (s *Server) offerJobKeys(ctx context.Context, os []offer) []*sealing.JobKey {
	out := make([]*sealing.JobKey, len(os))
	var wg sync.WaitGroup
	// One deadline for the whole fan-out: silent nodes cost one timeout together, not one each. The manager bounds
	// how many jobKeyFor frames are written at once; waiting takes no slot.
	ctx, cancel := context.WithTimeout(ctx, s.nodes.PerBuyerWait())
	defer cancel()
	refuse := sync.OnceValue(s.refuseSealedChat)
	for i, o := range os {
		if o.modelInfo.Task == protocol.TaskChat && refuse()[o.node] {
			continue
		}
		if o.pseudo == "" {
			out[i] = s.nodes.JobKey(o.node)
			continue
		}
		wg.Add(1)
		go func(i int, o offer) {
			defer wg.Done()
			jk, err := s.nodes.BuyerJobKey(ctx, o.node, o.pseudo)
			if err != nil {
				slog.Info("per-buyer job key unavailable; device left out of the key list", "alias", s.offerAlias(o), "err", err)
				return
			}
			out[i] = jk
		}(i, o)
	}
	wg.Wait()
	return out
}

// sealedLimiter is a token bucket per key ("k:<id>", sealing.ratePerSec) and per node ("n:<name>",
// sealing.nodeRatePerSec) for sealed requests; burst = one second's worth.
type sealedLimiter struct {
	mu sync.Mutex
	b  map[string]*bucket
}

// withTokenFloor raises u to at least floor tokens in total (input first), or returns the floor when u is nil.
func withTokenFloor(u *protocol.Usage, floor int64) *protocol.Usage {
	if u == nil {
		return &protocol.Usage{InputTokens: floor}
	}
	c := *u
	if c.Total() < floor {
		c.InputTokens += floor - c.Total()
	}
	return &c
}

type bucket struct {
	tokens float64
	last   time.Time
}

func (l *sealedLimiter) allow(key string, rate int, now time.Time) (retry int, ok bool) {
	if rate <= 0 {
		return 0, true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.b == nil {
		l.b = map[string]*bucket{}
	}
	if len(l.b) > 100_000 { // forget idle keys
		for k, v := range l.b {
			if now.Sub(v.last) > time.Minute {
				delete(l.b, k)
			}
		}
	}
	b := l.b[key]
	if b == nil {
		b = &bucket{tokens: float64(rate), last: now}
		l.b[key] = b
	}
	b.tokens = min(float64(rate), b.tokens+now.Sub(b.last).Seconds()*float64(rate))
	b.last = now
	if b.tokens < 1 {
		return 1, false
	}
	b.tokens--
	return 0, true
}

// sealingOffers are the nodes (best first) this request's key may use for model id: the market's buyer view.
func (s *Server) sealingOffers(ri *reqInfo, id string) []offer {
	os, _ := s.offers(s.buyerOf(ri), id, s.nodes.Candidates(id)) // none on a failure
	return os
}

// onlySealedNode narrows a run's selector to the node a sealed request is addressed to (no other node can open it,
// so a transport failure is not retried elsewhere).
func onlySealedNode(sel nodes.Selector, node string) nodes.Selector {
	return func(cs []nodes.Candidate) []string {
		names := []string{}
		if sel == nil {
			for _, c := range cs {
				names = append(names, c.Name)
			}
		} else {
			names = sel(cs)
		}
		for _, n := range names {
			if n == node {
				return []string{node}
			}
		}
		return nil
	}
}

// sealingKeysAPI is GET /v1/sealing/keys?model=<id>[&bytes=<body size>]: the signed job keys of the nodes this key may
// use for the model, best first (docs/E2E.md §5). Clients verify each bundle and pin the device key themselves.
func (s *Server) sealingKeysAPI(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	if r.Method != http.MethodGet {
		notAllowed(w, "GET", false)
		return
	}
	id := r.URL.Query().Get("model")
	if id == "" {
		apierr.Write(w, apierr.BadRequest, "model is required (?model=<id>)")
		return
	}
	ri := info(r)
	if !p.Allows(id) || !s.nodes.Has(id) || !s.visibleTo(p, id) {
		apierr.Write(w, apierr.ModelNotFound, s.noModelFor(p, id))
		return
	}
	ri.model = id
	if s.creditsMode() {
		n, _ := strconv.Atoi(r.URL.Query().Get("bytes")) // the size of the body to come; without it, a small request
		ri.class = credits.ClassOf(n)
		s.creditSealingKeys(r.Context(), w, ri, id) // credits_market.go: tier order, a price per bundle
		return
	}
	keys := []map[string]any{}
	os := s.sealingOffers(ri, id)
	jks := s.offerJobKeys(r.Context(), os)
	for i, o := range os {
		jk := jks[i]
		if jk == nil {
			continue
		}
		fp := jk.Fingerprint()
		keys = append(keys, map[string]any{"node": s.bindingName(o), "jobKey": jk, "fingerprint": fp, "short": sealing.Short(fp), "task": o.modelInfo.Task}) // alias.go
	}
	writeJSON(w, 200, map[string]any{"model": id, "keys": keys})
}

// sealingJSON is the job key summary GET /v1/nodes shows (owner/admin view): kid, expiry and the fingerprint to
// compare with the node's screen; nil when the node takes no sealed runs.
func sealingJSON(jk *sealing.JobKey) any {
	if jk == nil {
		return nil
	}
	fp := jk.Fingerprint()
	return map[string]any{"kid": jk.KID, "exp": jk.Exp, "alg": jk.Device.Alg, "fingerprint": fp, "short": sealing.Short(fp)}
}
