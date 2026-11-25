// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/nodes"
	"kinherd.dev/hub/server/internal/packages"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/revocation"
	"kinherd.dev/hub/server/internal/store"
)

// Signed revocation lists (docs/REVOCATION.md). The effective list is the stored list with the highest serial
// whose signature verifies against the publisher keys trusted now. While it names a package or recipe, the hub
// neither routes to it, nor serves its files, nor pushes, lists or shares it. Once any list was stored, the hub
// fails closed for other owners: while no valid list is in effect or it is past its notAfter, other owners' jobs
// (market, groups, credits) are refused until a fresh list is uploaded.

// revocationRows is how many stored lists are considered (newest first) when picking the effective one.
const revocationRows = 64

type revocationState struct {
	mu        sync.RWMutex
	list      *revocation.List // the effective list, nil when none
	signer    string
	published bool   // a list was ever stored (or the store could not be read)
	problem   string // why there is no effective list although lists were published
}

// refreshRevocations picks the effective list again (after an upload or a trust change).
func (s *Server) refreshRevocations() {
	rows, err := s.st.RevocationLists(revocationRows)
	s.revs.mu.Lock()
	defer s.revs.mu.Unlock()
	if err != nil { // fail closed: keep what is in effect, and refuse other owners if nothing is
		slog.Error("loading revocation lists failed", "err", err)
		s.revs.published = true
		if s.revs.list == nil {
			s.revs.problem = "the stored revocation lists could not be read"
		}
		return
	}
	s.revs.published = len(rows) > 0
	s.revs.list, s.revs.signer, s.revs.problem = nil, "", ""
	for _, row := range rows {
		l, err := revocation.Parse([]byte(row.Doc))
		if err != nil {
			slog.Warn("stored revocation list no longer parses", "serial", row.Serial, "err", err)
			continue
		}
		kid, err := l.Verify(s.keys)
		if err != nil { // e.g. its publisher key was removed: the next lower list counts
			slog.Warn("stored revocation list not signed by a trusted key now; skipped", "serial", row.Serial, "keyId", kid, "err", err)
			continue
		}
		s.revs.list, s.revs.signer = l, kid
		break
	}
	if s.revs.published && s.revs.list == nil {
		s.revs.problem = "no stored revocation list is signed by a publisher key this hub trusts now"
	}
	s.invalidateMarketCache() // shareable: a revoked package is no longer there for sharing
}

func (s *Server) revList() *revocation.List {
	s.revs.mu.RLock()
	defer s.revs.mu.RUnlock()
	return s.revs.list
}

// revocationsPublished: the hub has stored lists, so nodes must fail closed (welcome "revocations").
func (s *Server) revocationsPublished() bool {
	s.revs.mu.RLock()
	defer s.revs.mu.RUnlock()
	return s.revs.published
}

// revocationsStale reports why other owners' jobs are refused now ("" when they are not): lists were published
// and none is in effect, or the one in effect is past its notAfter.
func (s *Server) revocationsStale(now time.Time) string {
	s.revs.mu.RLock()
	defer s.revs.mu.RUnlock()
	switch {
	case !s.revs.published:
		return ""
	case s.revs.list == nil:
		return s.revs.problem
	case s.revs.list.Expired(now):
		return fmt.Sprintf("the revocation list (serial %d) expired at %s; upload a freshly signed one", s.revs.list.Serial, s.revs.list.NotAfter.Format(time.RFC3339))
	}
	return ""
}

// modelRevoked: a node's model the effective list names (nodes.Manager.Blocked).
func (s *Server) modelRevoked(mo protocol.Model) bool {
	return s.revList().PackageRevoked(mo.ID, mo.Version, mo.ManifestSHA256)
}

func storedManifestSum(p *packages.Package) string {
	sum := sha256.Sum256(p.Manifest)
	return hex.EncodeToString(sum[:])
}

// packageRevoked: a stored package the effective list names.
func (s *Server) packageRevoked(p *packages.Package) bool {
	return s.revList().PackageRevoked(p.ID, p.Version, storedManifestSum(p))
}

// recipeRevoked: a recipe version the effective list names.
func (s *Server) recipeRevoked(id string, version int) bool {
	return s.revList().RecipeRevoked(id, int64(version))
}

// otherOwnerFn tells, for a node's key id, whether it belongs to another owner than the caller (the run frame's
// "otherOwner").
func (s *Server) otherOwnerFn(ri *reqInfo) func(int64) bool {
	owner := store.HomeOwner
	if ri != nil && ri.principal != nil {
		owner = ri.principal.Owner
	}
	return func(keyID int64) bool { return s.ownerOfKey(keyID) != owner }
}

func (s *Server) revocationsFrame() []byte {
	var raw json.RawMessage
	if l := s.revList(); l != nil {
		raw = l.Canonical()
	}
	frame, _ := json.Marshal(protocol.Revocations{Type: protocol.TypeRevocations, List: raw})
	return frame
}

// pushRevocations sends the current list to one node (nothing before the first list).
func (s *Server) pushRevocations(n *nodes.Node) {
	if !s.revocationsPublished() {
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
	defer cancel()
	if err := s.nodes.Send(ctx, n.Name, s.revocationsFrame()); err != nil {
		slog.Debug("revocations push failed", "node", n.Name, "err", err)
	}
}

// pushRevocationsAll sends the list and then the recipes (without the revoked ones) to every connected node.
func (s *Server) pushRevocationsAll() int {
	ns := s.nodes.WSNodes()
	for _, n := range ns {
		go func() {
			s.pushRevocations(n)
			s.pushRecipes(n)
		}()
	}
	return len(ns)
}

// addRevocationList checks and stores an uploaded list: signed by a key the hub trusts now, not expired, not issued
// in the future, and with a serial above every stored one.
func (s *Server) addRevocationList(body []byte) (*revocation.List, string, int, error) {
	l, err := revocation.Parse(body)
	if err != nil {
		return nil, "", 0, err
	}
	kid, err := l.Check(s.keys, time.Now())
	if err != nil {
		return nil, kid, 0, err
	}
	if err := s.st.AddRevocationList(store.RevocationList{Serial: l.Serial, Doc: string(l.Canonical()), Signer: kid, NotAfter: l.NotAfter}); err != nil {
		return nil, kid, 0, err
	}
	slog.Info("revocation list stored", "serial", l.Serial, "signer", kid, "packages", len(l.Packages), "recipes", len(l.Recipes),
		"notAfter", l.NotAfter.Format(time.RFC3339))
	s.refreshRevocations()
	return l, kid, s.pushRevocationsAll(), nil
}

func revocationJSON(l *revocation.List, signer string, now time.Time) map[string]any {
	if l == nil {
		return nil
	}
	pkgs, recs := l.Packages, l.Recipes
	if pkgs == nil {
		pkgs = []revocation.Package{}
	}
	if recs == nil {
		recs = []revocation.Recipe{}
	}
	return map[string]any{"serial": l.Serial, "signer": signer, "issuedAt": l.IssuedAt.Format(revocation.TimeLayout),
		"notAfter": l.NotAfter.Format(revocation.TimeLayout), "expired": l.Expired(now), "packages": pkgs, "recipes": recs, "note": l.Note}
}

// adminRevocations serves GET and POST /v1/admin/revocations.
func (s *Server) adminRevocations(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		rows, err := s.st.RevocationLists(revocationRows)
		if err != nil {
			apierr.Write(w, apierr.Internal, "reading the revocation lists failed")
			return
		}
		now := time.Now()
		s.revs.mu.RLock()
		cur, signer, published := s.revs.list, s.revs.signer, s.revs.published
		s.revs.mu.RUnlock()
		if rows == nil {
			rows = []store.RevocationList{}
		}
		res := map[string]any{"published": published, "current": revocationJSON(cur, signer, now), "lists": rows}
		if why := s.revocationsStale(now); why != "" {
			res["otherOwnersRefused"] = why
		}
		writeJSON(w, 200, res)
	case http.MethodPost:
		body, ok := readBody(w, r, revocation.MaxBytes, apierr.Write)
		if !ok {
			return
		}
		l, kid, pushed, err := s.addRevocationList(body)
		switch {
		case err == nil:
			s.st.Record(store.Entry{Time: time.Now().UTC(), Key: "admin", IP: info(r).ip, Method: "REVOCATIONS", Endpoint: fmt.Sprintf("stored revocation list %d signed by %s", l.Serial, kid), Status: 201})
			writeJSON(w, 201, map[string]any{"list": map[string]any{"serial": l.Serial, "signer": kid, "notAfter": l.NotAfter.Format(revocation.TimeLayout)}, "pushedTo": pushed})
		case errors.Is(err, store.ErrRevocationSerial):
			apierr.Write(w, apierr.Conflict, err.Error()+": raise serial")
		case errors.Is(err, revocation.ErrUntrusted), errors.Is(err, revocation.ErrBadSig):
			apierr.Write(w, apierr.Forbidden, err.Error())
		case errors.Is(err, revocation.ErrInvalid), errors.Is(err, revocation.ErrExpired), errors.Is(err, revocation.ErrNotYet):
			apierr.Write(w, apierr.BadRequest, err.Error())
		default:
			slog.Error("storing revocation list failed", "err", err)
			apierr.Write(w, apierr.Internal, "storing the revocation list failed")
		}
	default:
		notAllowed(w, "GET, POST", false)
	}
}

// nodeRevocations serves GET /v1/revocations (node and admin keys): the current list, so nodes can poll it.
func (s *Server) nodeRevocations(w http.ResponseWriter) {
	var raw json.RawMessage
	if l := s.revList(); l != nil {
		raw = l.Canonical()
	}
	writeJSON(w, 200, map[string]any{"published": s.revocationsPublished(), "list": raw})
}
