// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/nodes"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/signing"
	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/internal/trustupdate"
	"kinherd.dev/hub/server/seed"
)

// Trust updates (docs/RECIPES.md, *Rotating the publisher key with a trust update*): the hub stores the signed
// chain and hands it to nodes, which verify and apply it themselves. The hub's own trust stays its configuration
// (trust.publisherKeys / AIGW_PUBLISHER_KEYS and trust.devKey).

// trustChain is the stored chain, parsed, by serial. An error is not "none".
func (s *Server) trustChain() ([]*trustupdate.Update, []store.TrustUpdate, error) {
	rows, err := s.st.TrustUpdates()
	if err != nil {
		slog.Warn("loading trust updates failed", "err", err)
		return nil, nil, err
	}
	var out []*trustupdate.Update
	var kept []store.TrustUpdate
	for _, row := range rows {
		u, err := trustupdate.Parse([]byte(row.Doc))
		if err != nil {
			slog.Warn("stored trust update no longer parses", "serial", row.Serial, "err", err)
			continue
		}
		out = append(out, u)
		kept = append(kept, row)
	}
	return out, kept, nil
}

// trustUpdatesJSON is the chain as sent to nodes (pairing answers, the trust frame, GET /v1/trust). A pairing answer goes
// out without a chain that cannot be read: the node gets it on its first connection.
func (s *Server) trustUpdatesJSON() ([]json.RawMessage, error) {
	chain, _, err := s.trustChain()
	out := make([]json.RawMessage, 0, len(chain))
	for _, u := range chain {
		out = append(out, json.RawMessage(u.Canonical()))
	}
	return out, err
}

// addTrustUpdate verifies an uploaded update against the stored chain and stores it; every connected node gets
// the chain again. It returns the update and how many nodes it was pushed to.
func (s *Server) addTrustUpdate(body []byte) (*trustupdate.Update, int, error) {
	u, err := trustupdate.Parse(body)
	if err != nil {
		return nil, 0, err
	}
	chain, _, err := s.trustChain()
	if err != nil {
		return nil, 0, err
	}
	if err := trustupdate.CheckNext(chain, trustupdate.KeyMap(s.publishersKeys()), u, time.Now()); err != nil {
		return nil, 0, err
	}
	// what a node does with it: signers trusted now, threshold met (revoked.go replays the chain the same way)
	s.trust.mu.RLock()
	broken, full, why := s.trust.broken, s.trust.full, s.trust.chainErr
	s.trust.mu.RUnlock()
	if broken {
		return nil, 0, fmt.Errorf("%w: the stored chain is broken (%s); repair it first (POST /v1/admin/trust/repair)", trustupdate.ErrGap, why)
	}
	if u.NotBefore.After(time.Now().Add(MaxAhead)) {
		return nil, 0, fmt.Errorf("%w: notBefore %s is more than %s ahead", trustupdate.ErrInvalid, u.NotBefore.Format(trustupdate.TimeLayout), MaxAhead)
	}
	at := time.Now()
	if at.Before(u.NotBefore) {
		at = u.NotBefore // stored ahead of its time; the hub, like nodes, applies it from notBefore on
	}
	if _, _, err := trustupdate.Apply(full, u, at); err != nil { // after every stored update, also those not due yet
		return nil, 0, err
	}
	signers, _ := u.Signers(trustupdate.KeyMap(allKeys(chain, s.publishersKeys())))
	if err := s.st.AddTrustUpdate(store.TrustUpdate{Serial: u.Serial, Prev: u.Prev, Doc: string(u.Canonical()), Signers: strings.Join(signers, ",")}); err != nil {
		return nil, 0, err
	}
	var added, removed []string
	for _, k := range u.Add {
		added = append(added, k.KeyID)
	}
	removed = u.Remove
	slog.Info("trust update stored", "serial", u.Serial, "prev", u.Prev, "signers", strings.Join(signers, ","), "add", strings.Join(added, ","),
		"remove", strings.Join(removed, ","), "notAfter", u.NotAfter.Format(time.RFC3339))
	s.refreshTrust()
	return u, s.pushTrustAll(), nil
}

func (s *Server) publishersKeys() []trustupdate.Key {
	var out []trustupdate.Key
	for _, p := range s.publishersJSON() {
		out = append(out, trustupdate.Key{KeyID: p["keyId"], PublicKey: p["publicKey"]})
	}
	return out
}

func allKeys(chain []*trustupdate.Update, base []trustupdate.Key) []trustupdate.Key {
	out := append([]trustupdate.Key(nil), base...)
	for _, u := range chain {
		out = append(out, u.Add...)
	}
	return out
}

// pushTrust sends {"type":"trust","updates":[…]} when the hub holds any update (older hubs never send it, and
// nodes ignore frame types they do not know). When they cannot be read it tries again while the connection lasts, and then
// sends the other lists once more: a key in the updates may have signed them.
func (s *Server) pushTrust(n *nodes.Node) {
	if s.sendTrust(n) || n.TrustOwed {
		return
	}
	n.TrustOwed = true
	slog.Warn("the node has no trust updates yet: trying again later", "node", n.Name)
	go func() {
		for wait := s.recipeRetry; ; wait = min(2*wait, 5*time.Minute) {
			select {
			case <-time.After(wait):
			case <-n.Done():
				return
			case <-s.ctx.Done():
				return
			}
			sent := false
			push(n, func(n *nodes.Node) {
				if sent = s.sendTrust(n); sent {
					n.TrustOwed = false
					s.pushRevocations(n)
					s.pushRecipes(n)
				}
			})
			if sent {
				return
			}
		}
	}()
}

// sendTrust sends n the trust updates, if there are any; false when they cannot be read.
func (s *Server) sendTrust(n *nodes.Node) bool {
	ups, err := s.trustUpdatesJSON()
	if err != nil {
		return false // logged by trustChain
	}
	if len(ups) == 0 {
		return true
	}
	frame, _ := json.Marshal(protocol.Trust{Type: protocol.TypeTrust, Updates: ups})
	ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
	defer cancel()
	if err := n.Send(ctx, frame); err != nil {
		slog.Debug("trust push failed", "node", n.Name, "err", err)
		return true
	}
	slog.Info("trust updates pushed", "node", n.Name, "updates", len(ups))
	return true
}

func (s *Server) pushTrustAll() int {
	ns := s.nodes.WSNodes()
	for _, n := range ns {
		go s.onWelcome(n)
	}
	return len(ns)
}

// onWelcome sends n every list, after each welcome and when the trust changed: the trust chain first, then the revocation list it verifies (revocations.go), then
// the recipes, which a key it adds may have signed, without those of a key it removed.
func (s *Server) onWelcome(n *nodes.Node) { push(n, s.pushTrust, s.pushRevocations, s.pushRecipes) }

// push runs lists for n, one caller after the other (nodes.Node.PushMu).
func push(n *nodes.Node, lists ...func(*nodes.Node)) {
	n.PushMu.Lock()
	defer n.PushMu.Unlock()
	for _, f := range lists {
		f(n)
	}
}

// adminTrustRepair serves POST /v1/admin/trust/repair {"fromSerial": N, "resetConfiguredRecord": bool}. It only
// repairs damage: it deletes the stored updates with serial ≥ N only when the replay stopped and N is at or after
// the serial where it stopped (validly applied updates, removals included, cannot be deleted), and starts a new
// record of configured keys only when the record is missing or unreadable. Each repair is logged and written to
// the audit log.
func (s *Server) adminTrustRepair(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		notAllowed(w, "POST", false)
		return
	}
	body, ok := readBody(w, r, 4<<10, apierr.Write)
	if !ok {
		return
	}
	var req struct {
		FromSerial            int64 `json:"fromSerial"`
		ResetConfiguredRecord bool  `json:"resetConfiguredRecord"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.FromSerial < 0 || (req.FromSerial == 0 && !req.ResetConfiguredRecord) {
		apierr.Write(w, apierr.BadRequest, `body: {"fromSerial": <serial ≥ 1>} and/or {"resetConfiguredRecord": true}`)
		return
	}
	s.trust.mu.RLock()
	stopAt, damage, stop, rec := s.trust.stopAt, s.trust.stopDamage, s.trust.stop, s.trust.rec
	s.trust.mu.RUnlock()
	switch {
	case req.FromSerial > 0 && stopAt == 0:
		apierr.Write(w, apierr.Conflict, "the stored trust chain replays cleanly: there is nothing to repair")
		return
	case req.FromSerial > 0 && !damage: // validly signed, refused only because of the configuration: fix that instead
		apierr.Write(w, apierr.Conflict, "the chain stops at a validly signed update ("+stop+"); fix the configured publisher keys instead of deleting it")
		return
	case req.FromSerial > 0 && req.FromSerial < stopAt:
		apierr.Write(w, apierr.Conflict, fmt.Sprintf("the chain stops at serial %d: only updates from there on can be deleted", stopAt))
		return
	case req.ResetConfiguredRecord && rec != recordMissing:
		apierr.Write(w, apierr.Conflict, "the record of configured publisher keys is not missing (it is readable, or cannot be read: fix the database instead): it is not reset")
		return
	}
	var willTrust []string
	if req.ResetConfiguredRecord {
		willTrust = s.chainAddedIfReset()
	}
	audit := func(what string) {
		s.st.Record(store.Entry{Time: time.Now().UTC(), Key: "admin", IP: s.storedIP(info(r).ip), Method: "TRUST-REPAIR", Endpoint: what, Status: 200})
	}
	var deleted int64
	if req.FromSerial > 0 {
		if err := s.forgetFrom(req.FromSerial); err != nil { // the records first: never deleted rows with a high applied serial
			apierr.Write(w, apierr.Conflict, "updating the trust replay records failed: "+err.Error())
			return
		}
		n, err := s.st.DeleteTrustUpdatesFrom(req.FromSerial)
		if err != nil {
			apierr.Write(w, apierr.Internal, "deleting trust updates failed")
			return
		}
		deleted = n
		slog.Warn("trust chain repaired: stored updates deleted", "fromSerial", req.FromSerial, "deleted", n)
		audit(fmt.Sprintf("deleted %d stored trust update(s) from serial %d", n, req.FromSerial))
	}
	if req.ResetConfiguredRecord {
		ever := map[string]bool{}
		for id := range s.cfgKeys {
			ever[id] = true
		}
		if err := s.writeConfiguredRecord(ever); err != nil {
			apierr.Write(w, apierr.Internal, "writing the record of configured keys failed")
			return
		}
		slog.Warn("record of configured publisher keys started again from the configuration", "keys", strings.Join(sortedKeys(s.cfgKeys), ","))
		audit("record of configured publisher keys started again: " + strings.Join(sortedKeys(s.cfgKeys), ","))
	}
	s.refreshTrust()
	s.pushTrustAll()
	writeJSON(w, 200, map[string]any{"deleted": deleted, "trustedKeys": s.keys.IDs(), "chainError": s.trustChainError(),
		"chainAddedKeysTrusted": willTrust})
}

// adminTrust serves /v1/admin/trust: GET the chain, POST a signed update.
func (s *Server) adminTrust(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		chain, rows, err := s.trustChain()
		if err != nil {
			apierr.Write(w, apierr.Internal, "reading the trust updates failed")
			return
		}
		type item struct {
			store.TrustUpdate
			Add       []trustupdate.Key `json:"add"`
			Remove    []string          `json:"remove"`
			NotBefore string            `json:"notBefore"`
			NotAfter  string            `json:"notAfter"`
			Doc       json.RawMessage   `json:"doc"`
		}
		out := []item{}
		for i, u := range chain {
			out = append(out, item{TrustUpdate: rows[i], Add: u.Add, Remove: u.Remove, NotBefore: u.NotBefore.Format(trustupdate.TimeLayout),
				NotAfter: u.NotAfter.Format(trustupdate.TimeLayout), Doc: u.Canonical()})
		}
		var serial int64
		if len(chain) > 0 {
			serial = chain[len(chain)-1].Serial
		}
		res := map[string]any{"updates": out, "serial": serial, "trustedKeys": s.keys.IDs()}
		if e := s.trustChainError(); e != "" {
			res["chainError"] = e // failing closed (revoked.go)
		}
		writeJSON(w, 200, res)
	case http.MethodPost:
		body, ok := readBody(w, r, trustupdate.MaxBytes, apierr.Write)
		if !ok {
			return
		}
		u, pushed, err := s.addTrustUpdate(body)
		switch {
		case err == nil:
			writeJSON(w, 201, map[string]any{"update": map[string]any{"serial": u.Serial, "prev": u.Prev}, "pushedTo": pushed})
		case errors.Is(err, store.ErrTrustSerialExists), errors.Is(err, trustupdate.ErrGap):
			apierr.Write(w, apierr.Conflict, err.Error())
		case errors.Is(err, trustupdate.ErrUnsigned), errors.Is(err, trustupdate.ErrBadSig), errors.Is(err, trustupdate.ErrUntrusted),
			errors.Is(err, trustupdate.ErrSelfSigned), errors.Is(err, trustupdate.ErrThreshold):
			apierr.Write(w, apierr.Forbidden, err.Error())
		case errors.Is(err, trustupdate.ErrInvalid), errors.Is(err, trustupdate.ErrExpired), errors.Is(err, trustupdate.ErrEmptyResult),
			errors.Is(err, trustupdate.ErrStale):
			apierr.Write(w, apierr.BadRequest, err.Error())
		default:
			slog.Error("storing trust update failed", "err", err)
			apierr.Write(w, apierr.Internal, "storing the trust update failed")
		}
	default:
		notAllowed(w, "GET, POST", false)
	}
}

// devKeyID is the keyId of the repository's DEV publisher key when this hub trusts it (trust.devKey, default
// off), else "".
func (s *Server) devKeyID() string {
	if !s.cfg.Trust.DevKey {
		return ""
	}
	k, err := signing.ParsePublic(seed.DevPublisherKey)
	if err != nil {
		return ""
	}
	return signing.KeyID(k)
}
