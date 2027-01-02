// SPDX-License-Identifier: Apache-2.0

package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/hub"
	"kinherd.dev/hub/node-linux/internal/pkg"
	"kinherd.dev/hub/node-linux/internal/trust"
)

// Signed revocation lists (docs/REVOCATION.md). The hub pushes its current list (revocations frame) and serves it
// at GET /v1/revocations, which the node asks after every welcome and every revocationFetchMinutes. A list is taken
// only when a publisher key the node trusts signed it, it is not expired, and its serial is not below the stored
// one (the serial never goes back). What it names stops at once: loaded packages are unloaded and every copy on
// disk moves to the quarantine (reason "revoked by list serial N"), chat models leave the hub's list, a waiting
// recipe is dropped and an applied one loses its tweaks.
//
// Max age: once the node has a list, or a welcome said the hub publishes lists, it refuses jobs for other owners
// (the run frame's "otherOwner") while the list is missing, expired, no longer signed by a trusted key, or not
// confirmed by the hub for longer than revocationMaxAgeHours. Own-owner jobs keep running; status says why.

// RevMaxStep is the largest serial jump a node takes from the list it holds (docs/REVOCATION.md).
const RevMaxStep = 1000

// revFile is <state>/revocations.json.
type revFile struct {
	PairedAt     string          `json:"pairedAt"`               // the pairing it belongs to
	List         json.RawMessage `json:"list,omitempty"`         // the signed list as received
	Serial       int64           `json:"serial"`                 // its serial: a lower one is refused
	CheckedAt    time.Time       `json:"checkedAt,omitzero"`     // the hub last sent this serial or a newer one
	HubPublishes bool            `json:"hubPublishes,omitempty"` // a welcome said so: the max-age rule applies
}

type revState struct {
	mu   sync.Mutex
	file revFile
	list *trust.RevList
}

// RevStatus is the revocations part of status.json.
type RevStatus struct {
	Serial       int64     `json:"serial,omitempty"`
	IssuedAt     time.Time `json:"issuedAt,omitzero"`
	NotAfter     time.Time `json:"notAfter,omitzero"`
	CheckedAt    time.Time `json:"checkedAt,omitzero"`
	HubPublishes bool      `json:"hubPublishes,omitempty"`
	// OtherOwners is "serving", "refused" or "" (no list and the hub does not publish one: no rule).
	OtherOwners string `json:"otherOwners,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

func (n *Node) revPath() string { return filepath.Join(n.Paths.State, "revocations.json") }

// loadRevocations reads the stored list (at start). One from another pairing is ignored.
func (n *Node) loadRevocations() {
	var f revFile
	b, err := os.ReadFile(n.revPath())
	switch {
	case errors.Is(err, os.ErrNotExist):
		return
	case err == nil:
		err = json.Unmarshal(b, &f)
	}
	if err != nil { // fail closed: the rule applies and no list is in hand until the hub sends one
		n.Log.Error("revocations.json unreadable: jobs of other owners are refused until the hub sends its list", "err", err)
		n.rev.mu.Lock()
		n.rev.file = revFile{PairedAt: n.pairedAt(), HubPublishes: true}
		n.rev.mu.Unlock()
		return
	}
	if f.PairedAt != n.pairedAt() {
		return
	}
	var l *trust.RevList
	if len(f.List) > 0 {
		if l, err = trust.ParseRevocations(f.List); err != nil {
			n.Log.Error("stored revocation list does not parse; waiting for the hub's", "err", err)
			l, f.CheckedAt = nil, time.Time{}
		}
	}
	n.rev.mu.Lock()
	n.rev.file, n.rev.list = f, l
	n.rev.mu.Unlock()
}

func (n *Node) pairedAt() string {
	if n.Creds == nil {
		return ""
	}
	return n.Creds.PairedAt
}

func (n *Node) revList() *trust.RevList {
	n.rev.mu.Lock()
	defer n.rev.mu.Unlock()
	return n.rev.list
}

// revokedPkg: the stored list names this loaded package.
func (n *Node) revokedPkg(p *pkg.Package) bool {
	return n.revList().PackageRevoked(p.Manifest.ID, p.Manifest.Version, p.ManifestSHA256)
}

// sharedBlocked says why jobs for other owners are refused now ("" when they are not).
func (n *Node) sharedBlocked(now time.Time) string {
	n.rev.mu.Lock()
	f, l := n.rev.file, n.rev.list
	n.rev.mu.Unlock()
	if f.Serial == 0 && !f.HubPublishes && l == nil {
		return "" // the hub has never published a list: no rule
	}
	if l == nil {
		return "no revocation list from the hub yet"
	}
	if _, err := l.Verify(n.Keys); err != nil {
		return fmt.Sprintf("revocation list serial %d is not signed by a publisher key this node trusts now", l.Serial)
	}
	if l.Expired(now) {
		return fmt.Sprintf("revocation list serial %d expired at %s", l.Serial, l.NotAfter.Format(time.RFC3339))
	}
	if f.CheckedAt.After(now.Add(trust.ClockSkew)) { // a clock moved back, or an edited file: not a confirmation
		return fmt.Sprintf("revocation list serial %d was confirmed in the future (%s): check the clock", l.Serial, f.CheckedAt.Format(time.RFC3339))
	}
	if age, max := now.Sub(f.CheckedAt), n.Settings.RevocationMaxAge(); age > max {
		return fmt.Sprintf("revocation list serial %d not confirmed by the hub for %s (max age %s)", l.Serial, age.Round(time.Minute), max)
	}
	return ""
}

func (n *Node) revStatus(now time.Time) *RevStatus {
	n.rev.mu.Lock()
	f, l := n.rev.file, n.rev.list
	n.rev.mu.Unlock()
	st := &RevStatus{Serial: f.Serial, CheckedAt: f.CheckedAt, HubPublishes: f.HubPublishes}
	if l != nil {
		st.IssuedAt, st.NotAfter = l.IssuedAt, l.NotAfter
	}
	if f.Serial == 0 && !f.HubPublishes && l == nil {
		return st
	}
	st.OtherOwners = "serving"
	if st.Reason = n.sharedBlocked(now); st.Reason != "" {
		st.OtherOwners = "refused"
	}
	return st
}

// saveRevLocked writes revocations.json (rev.mu held).
func (n *Node) saveRevLocked() {
	if err := config.WriteJSON(n.revPath(), n.rev.file); err != nil {
		n.Log.Warn("cannot save revocations.json", "err", err)
	}
}

// hubPublishes records that the hub publishes lists (a welcome or GET /v1/revocations said so); it is never unset
// for this pairing.
func (n *Node) hubPublishes() {
	n.rev.mu.Lock()
	defer n.rev.mu.Unlock()
	if n.rev.file.HubPublishes && n.rev.file.PairedAt == n.pairedAt() {
		return
	}
	n.rev.file.HubPublishes, n.rev.file.PairedAt = true, n.pairedAt()
	n.saveRevLocked()
	n.Log.Info("the hub publishes revocation lists: jobs of other owners need a fresh list")
}

// acceptRevocations takes a list from the hub. It returns whether the list changed what is revoked.
func (n *Node) acceptRevocations(raw json.RawMessage, now time.Time) (bool, error) {
	l, err := trust.ParseRevocations(raw)
	if err != nil {
		return false, err
	}
	kid, err := l.Check(n.Keys, now)
	if err != nil {
		return false, err
	}
	canon, _ := trust.Canonical(l.Doc)
	n.rev.mu.Lock()
	defer n.rev.mu.Unlock()
	cur, held := n.rev.file, n.rev.list
	if cur.PairedAt != n.pairedAt() { // another pairing's list counts for nothing here
		cur, held = revFile{PairedAt: n.pairedAt()}, nil
	}
	switch {
	case cur.Serial > 0 && l.Serial > cur.Serial+RevMaxStep:
		return false, fmt.Errorf("%w: serial %d jumps more than %d above %d", trust.ErrRevInvalid, l.Serial, RevMaxStep, cur.Serial)
	case l.Serial < cur.Serial:
		return false, fmt.Errorf("%w: serial %d, this node has %d", trust.ErrRevStale, l.Serial, cur.Serial)
	case l.Serial == cur.Serial && held != nil:
		old, _ := trust.Canonical(held.Doc)
		if !bytes.Equal(old, canon) {
			return false, fmt.Errorf("%w: a different list with serial %d", trust.ErrRevStale, l.Serial)
		}
		cur.CheckedAt = now // confirmed
		n.rev.file = cur
		n.saveRevLocked()
		return false, nil
	}
	cur.List, cur.Serial, cur.CheckedAt, cur.HubPublishes = canon, l.Serial, now, true
	n.rev.file, n.rev.list = cur, l
	n.saveRevLocked()
	n.Log.Info("revocation list applied", "serial", l.Serial, "signer", kid, "packages", len(l.Packages), "recipes", len(l.Recipes),
		"notAfter", l.NotAfter.Format(time.RFC3339))
	return true, nil
}

// onRevocations handles the hub's {"type":"revocations","list":…} frame.
func (n *Node) onRevocations(data []byte) {
	var f hub.Revocations
	if err := json.Unmarshal(data, &f); err != nil {
		n.Log.Warn("bad revocations frame", "err", err)
		return
	}
	n.hubPublishes() // a hub only sends the frame once it publishes lists
	n.takeRevocations(f.List)
}

func (n *Node) takeRevocations(raw json.RawMessage) {
	if len(raw) == 0 || string(raw) == "null" {
		return
	}
	changed, err := n.acceptRevocations(raw, time.Now())
	if err != nil {
		n.Log.Warn("revocation list refused", "reason", err)
		return
	}
	if changed {
		n.activate() // at once: enforcing waits for a recipe install that is running
		n.enforceRevocations()
	}
}

// fetchRevocations asks the hub for its list (GET /v1/revocations).
func (n *Node) fetchRevocations(ctx context.Context) error {
	if n.Creds == nil || n.Creds.Token == "" {
		return nil
	}
	var b []byte
	var err error
	for _, e := range n.hubEndpoints() {
		if b, err = n.getRevocations(ctx, e); err == nil {
			break
		}
	}
	if err != nil || b == nil {
		return err
	}
	var out struct {
		Published bool            `json:"published"`
		List      json.RawMessage `json:"list"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return fmt.Errorf("GET /v1/revocations: %w", err)
	}
	if out.Published {
		n.hubPublishes()
	}
	n.takeRevocations(out.List)
	return nil
}

// getRevocations asks one address of the hub; nil: a hub from before revocation lists.
func (n *Node) getRevocations(ctx context.Context, e hub.Endpoint) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, httpBase(e.URL)+"/v1/revocations", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+n.Creds.Token)
	res, err := hub.HTTPClient(e.CertSHA256, 30*time.Second).Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET /v1/revocations: %s", res.Status)
	}
	return io.ReadAll(io.LimitReader(res.Body, trust.RevMaxBytes+4096))
}

// revocationLoop fetches the list every revocationFetchMinutes, and right after each welcome.
func (n *Node) revocationLoop(ctx context.Context, welcomed <-chan struct{}) {
	t := time.NewTicker(n.Settings.RevocationFetch())
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-welcomed:
		case <-t.C:
		}
		if err := n.fetchRevocations(ctx); err != nil && ctx.Err() == nil {
			n.Log.Debug("revocation list fetch failed", "err", err)
		}
	}
}

// enforceRevocations applies the stored list: it unloads what it names, quarantines every copy on disk and stops
// revoked recipes. It is serialised with recipe installs (enforceMu).
func (n *Node) enforceRevocations() []pkg.Quarantined {
	n.enforceMu.Lock()
	defer n.enforceMu.Unlock()
	return n.enforceRevocationsLocked()
}

func (n *Node) enforceRevocationsLocked() []pkg.Quarantined {
	l := n.revList()
	if l == nil {
		return nil
	}
	reason := fmt.Sprintf("revoked by list serial %d", l.Serial)
	n.mu.Lock()
	var drop []*slot
	for id, s := range n.slots {
		if n.revokedPkg(s.pkg) {
			drop = append(drop, s)
			delete(n.slots, id)
		}
	}
	n.mu.Unlock()
	for _, s := range drop {
		n.unload(s)
		n.Log.Warn("model unloaded: "+reason, "model", s.pkg.Manifest.ID, "version", s.pkg.Manifest.Version)
	}
	moved, failed := pkg.QuarantineMatching(n.Paths.Models(), l.PackageRevoked, reason, time.Now())
	for _, q := range moved {
		n.Log.Warn("package quarantined: "+reason, "model", q.ID, "version", q.Version, "dir", q.Dir)
	}
	n.mu.Lock()
	for _, q := range moved {
		delete(n.rejected, q.ID)
		delete(n.quarFailed, q.ID)
	}
	for dir, why := range failed {
		n.Log.Error("revoked package could not be moved to quarantine; it is not loaded", "dir", dir, "err", why)
		n.quarFailed[dir] = reason + "; moving it to quarantine failed: " + why
		n.rejected[dir] = n.quarFailed[dir]
	}
	n.mu.Unlock()
	n.dropRevokedRecipe(l, moved)
	n.activate() // a revoked model's llama-server stops and gives its memory back
	for _, c := range n.llms {
		if l.PackageRevoked(c.ID, llmVersion(c.Version), "") {
			n.Log.Warn("chat model stopped: "+reason, "model", c.ID)
		}
	}
	n.nudge() // the hub sees the model list without them now
	return moved
}

func llmVersion(v string) string {
	if v == "" {
		return "1"
	}
	return v
}

// dropRevokedRecipe: a waiting recipe the list names is dropped; an applied one is marked revoked and loses its
// model tweaks, as do the quarantined models (dropUntrustedRecipe).
func (n *Node) dropRevokedRecipe(l *trust.RevList, moved []pkg.Quarantined) {
	n.mu.Lock()
	if n.pendingRc != nil {
		var r recipe
		if doc, err := trust.ParseObject(n.pendingRc); err == nil {
			b, _ := json.Marshal(doc)
			_ = json.Unmarshal(b, &r)
		}
		if l.RecipeRevoked(r.ID, int64(r.Version)) {
			n.pendingRc = nil
			n.recipeMsg = fmt.Sprintf("pending recipe %s v%d dropped: revoked by list serial %d", r.ID, r.Version, l.Serial)
		}
	}
	n.mu.Unlock()
	st := n.readRecipeState()
	if st.ID != "" && st.Status != "revoked" && l.RecipeRevoked(st.ID, int64(st.Version)) {
		st.Status, st.Models = "revoked", nil
		st.Notes = fmt.Sprintf("revoked by list serial %d", l.Serial)
		n.saveRecipeState(st)
		n.Log.Warn("recipe no longer applies: "+st.Notes, "id", st.ID, "version", st.Version)
		n.setRecipeMsg(fmt.Sprintf("%s v%d revoked: %s", st.ID, st.Version, st.Notes))
	}
	n.dropUntrustedRecipe(moved) // the quarantined models' tweaks
}

// otherOwnerBlocked: the job in ctx is for another owner and the max-age rule refuses it now ("" otherwise).
func (n *Node) otherOwnerBlocked(ctx context.Context) string {
	if other, known := hub.OtherOwner(ctx); known && !other { // unknown counts as another owner (fail closed)
		return ""
	}
	if why := n.sharedBlocked(time.Now()); why != "" {
		return "jobs of other owners are refused: " + why
	}
	return ""
}
