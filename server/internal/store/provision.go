// SPDX-License-Identifier: Apache-2.0

package store

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Provision requests (docs/PROVISION.md): a group's owner asks the group's members to run one exact signed recipe;
// members opt their own devices in with their own limits. Phase 1: inside one trusted group, free, public content.
const provisionSchema = `
CREATE TABLE IF NOT EXISTS provision_requests (
  id               INTEGER PRIMARY KEY,
  group_id         INTEGER NOT NULL REFERENCES groups_(id) ON DELETE CASCADE,
  requester_id     INTEGER NOT NULL REFERENCES owners(id),
  recipe_id        TEXT NOT NULL,
  recipe_version   INTEGER NOT NULL,
  recipe_sha256    TEXT NOT NULL,
  models           TEXT NOT NULL DEFAULT '',
  capacity_nodes   INTEGER NOT NULL DEFAULT 1,
  capacity_min_tps REAL NOT NULL DEFAULT 0,
  privacy_class    TEXT NOT NULL,
  credits_offered  INTEGER NOT NULL DEFAULT 0,
  note             TEXT NOT NULL DEFAULT '',
  valid_until      INTEGER NOT NULL,
  status           TEXT NOT NULL CHECK (status IN ('open','closed','expired')),
  created_at       INTEGER NOT NULL,
  closed_at        INTEGER,
  closed_reason    TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS provision_requests_group ON provision_requests(group_id, status);

CREATE TABLE IF NOT EXISTS provision_optins (
  request_id   INTEGER NOT NULL REFERENCES provision_requests(id) ON DELETE CASCADE,
  owner_id     INTEGER NOT NULL REFERENCES owners(id),
  node_key_id  INTEGER NOT NULL REFERENCES keys(id),
  limits       TEXT NOT NULL DEFAULT '{}',
  status       TEXT NOT NULL CHECK (status IN ('offered','applying','gating','serving','paused','failed','withdrawn')),
  gate_result  TEXT NOT NULL DEFAULT '',
  opted_in_at  INTEGER NOT NULL,
  updated_at   INTEGER NOT NULL,
  withdrawn_at INTEGER,
  PRIMARY KEY (request_id, node_key_id)
);
CREATE INDEX IF NOT EXISTS provision_optins_owner ON provision_optins(owner_id);
CREATE INDEX IF NOT EXISTS provision_optins_key ON provision_optins(node_key_id);
`

// Request states. A request whose valid_until has passed reads as expired even before ExpireProvisionRequests
// writes it.
const (
	ProvisionOpen    = "open"
	ProvisionClosed  = "closed"
	ProvisionExpired = "expired"
)

// Opt-in states.
const (
	OptinOffered   = "offered"
	OptinApplying  = "applying"
	OptinGating    = "gating"
	OptinServing   = "serving"
	OptinPaused    = "paused"
	OptinFailed    = "failed"
	OptinWithdrawn = "withdrawn"
)

// OptinStates lists every opt-in state, in display order.
var OptinStates = []string{OptinOffered, OptinApplying, OptinGating, OptinServing, OptinPaused, OptinFailed, OptinWithdrawn}

// Privacy classes (docs/PROVISION.md, "Privacy class"). Phase 1 accepts public-content only.
const (
	PrivacyPublicContent = "public-content"
	PrivacyPersonal      = "personal"
)

// Why a request closed or an opt-in was withdrawn (events and closedReason).
const (
	ReasonClosed        = "closed"         // the requester or the group's owner closed the request
	ReasonExpired       = "expired"        // validUntil passed
	ReasonRevoked       = "revoked"        // the recipe, a package it names or its signer is revoked
	ReasonWithdrawn     = "withdrawn"      // the device's owner withdrew it
	ReasonLeftGroup     = "left-group"     // the device's owner left or was removed from the group
	ReasonDeviceRemoved = "device-removed" // the node key was revoked or its approval rejected
)

// Outbox event types of provision requests (docs/SERVER.md, "Events and webhooks"); the account events use the
// same names with dashes.
const (
	EventProvisionRequested = "provision.requested"
	EventProvisionClosed    = "provision.closed"
	EventProvisionOptin     = "provision.optin"
	EventProvisionWithdrawn = "provision.withdrawn"
)

// ProvisionEventData is the "data" of a provision event: ids only.
type ProvisionEventData struct {
	Request int64  `json:"request"`
	Group   int64  `json:"group"`
	Node    int64  `json:"node,omitempty"`   // the opted-in node's key id
	Reason  string `json:"reason,omitempty"` // closed and withdrawn: why
}

// ProvisionEventDetail is the account event's detail for d.
func ProvisionEventDetail(d ProvisionEventData) string {
	detail := strconv.FormatInt(d.Request, 10) + " group " + strconv.FormatInt(d.Group, 10)
	if d.Node != 0 {
		detail += " node " + strconv.FormatInt(d.Node, 10)
	}
	if d.Reason != "" {
		detail += " " + d.Reason
	}
	return detail
}

// Abuse limits (phase 1).
const (
	MaxOpenProvisionPerGroup  = 3
	MaxOpenProvisionPerRecipe = 1
	MaxProvisionValidity      = 30 * 24 * time.Hour
	MaxProvisionNodes         = 50
	MaxProvisionMinTPS        = 10000
	MaxProvisionNote          = 280
	DefaultOptinMaxPerHour    = 60
	MaxOptinMaxPerHour        = 600
)

var (
	ErrNoProvisionRequest = errors.New("no such provision request")
	ErrProvisionNotOpen   = errors.New("this provision request is closed")
	ErrNoOptin            = errors.New("no such opt-in")
	ErrOptinExists        = errors.New("this device is already opted in")
	ErrProvisionLimit     = errors.New("too many open provision requests")
	ErrNotRequester       = errors.New("only the group's owner can create provision requests")
	ErrNotCloser          = errors.New("only the requester or the group's owner can close a request")
	ErrOptinNotYourNode   = errors.New("nodeKeyId: only your own approved devices can be opted in")
)

// ProvisionRequest is one request, as the API shows it.
type ProvisionRequest struct {
	ID             int64      `json:"id"`
	Group          int64      `json:"group"`
	Requester      int64      `json:"requester"`
	RequesterName  string     `json:"requesterName"`
	RecipeID       string     `json:"recipeId"`
	RecipeVersion  int        `json:"recipeVersion"`
	RecipeSHA256   string     `json:"recipeSha256"`
	Models         []string   `json:"models"`
	CapacityNodes  int        `json:"capacityNodes"`
	CapacityMinTPS float64    `json:"capacityMinTps"`
	PrivacyClass   string     `json:"privacyClass"`
	CreditsOffered int64      `json:"creditsOffered"`
	Note           string     `json:"note"`
	ValidUntil     time.Time  `json:"validUntil"`
	Status         string     `json:"status"`
	CreatedAt      time.Time  `json:"createdAt"`
	ClosedAt       *time.Time `json:"closedAt,omitempty"`
	ClosedReason   string     `json:"closedReason,omitempty"` // closed | expired | revoked
}

// NewProvisionRequest is what a requester submits; the server fills RecipeSHA256 and Models from the stored
// recipe it verified.
type NewProvisionRequest struct {
	Group          int64
	Requester      int64
	RecipeID       string
	RecipeVersion  int
	RecipeSHA256   string
	Models         []string
	CapacityNodes  int
	CapacityMinTPS float64
	PrivacyClass   string
	CreditsOffered int64
	Note           string
	ValidUntil     time.Time
}

// ProvisionHours is the local-time window an opt-in serves in ("HH:MM"; from > to spans midnight).
type ProvisionHours struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// ProvisionLimits are an owner's limits for one opt-in (docs/PROVISION.md, "Owner limits").
type ProvisionLimits struct {
	WifiOnly     bool            `json:"wifiOnly"`
	ChargingOnly bool            `json:"chargingOnly"`
	Hours        *ProvisionHours `json:"hours,omitempty"`
	MaxPerHour   int             `json:"maxPerHour"`
}

var hhmmRe = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)

// ParseProvisionLimits validates an opt-in's limits JSON (empty = the defaults): unknown fields are refused,
// maxPerHour is 1..600 (0 or absent = 60), hours.from and hours.to are HH:MM and differ.
func ParseProvisionLimits(raw []byte) (ProvisionLimits, error) {
	var l ProvisionLimits
	if t := bytes.TrimSpace(raw); len(t) > 0 && !bytes.Equal(t, []byte("null")) {
		dec := json.NewDecoder(bytes.NewReader(t))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&l); err != nil {
			return ProvisionLimits{}, errors.New("limits: an object with wifiOnly, chargingOnly, hours {from, to} and maxPerHour")
		}
		if dec.More() {
			return ProvisionLimits{}, errors.New("limits: one JSON object")
		}
	}
	return l, l.normalize()
}

func (l *ProvisionLimits) normalize() error {
	switch {
	case l.MaxPerHour == 0:
		l.MaxPerHour = DefaultOptinMaxPerHour
	case l.MaxPerHour < 1 || l.MaxPerHour > MaxOptinMaxPerHour:
		return fmt.Errorf("limits.maxPerHour: 1 to %d", MaxOptinMaxPerHour)
	}
	if h := l.Hours; h != nil {
		if !hhmmRe.MatchString(h.From) || !hhmmRe.MatchString(h.To) {
			return errors.New("limits.hours: from and to as HH:MM (00:00 to 23:59)")
		}
		if h.From == h.To {
			return errors.New("limits.hours: from and to must differ (leave hours out to serve at any time)")
		}
	}
	return nil
}

// ProvisionOptin is one device's opt-in.
type ProvisionOptin struct {
	Request     int64           `json:"request"`
	Owner       int64           `json:"owner"`
	OwnerName   string          `json:"ownerName,omitempty"`
	NodeKeyID   int64           `json:"nodeKeyId"`
	Node        string          `json:"node,omitempty"`
	Limits      ProvisionLimits `json:"limits"`
	Status      string          `json:"status"`
	GateResult  string          `json:"gateResult,omitempty"`
	OptedInAt   time.Time       `json:"optedInAt"`
	UpdatedAt   time.Time       `json:"updatedAt"`
	WithdrawnAt *time.Time      `json:"withdrawnAt,omitempty"`
}

const provisionCols = `r.id,r.group_id,r.requester_id,o.name,r.recipe_id,r.recipe_version,r.recipe_sha256,r.models,r.capacity_nodes,
	r.capacity_min_tps,r.privacy_class,r.credits_offered,r.note,r.valid_until,r.status,r.created_at,r.closed_at,r.closed_reason`

func scanProvision(sc interface{ Scan(...any) error }, now time.Time) (ProvisionRequest, error) {
	var p ProvisionRequest
	var models string
	var until, created int64
	var closed sql.NullInt64
	if err := sc.Scan(&p.ID, &p.Group, &p.Requester, &p.RequesterName, &p.RecipeID, &p.RecipeVersion, &p.RecipeSHA256, &models,
		&p.CapacityNodes, &p.CapacityMinTPS, &p.PrivacyClass, &p.CreditsOffered, &p.Note, &until, &p.Status, &created, &closed, &p.ClosedReason); err != nil {
		return ProvisionRequest{}, err
	}
	p.Models = []string{}
	if models != "" {
		p.Models = strings.Split(models, ",")
	}
	p.ValidUntil, p.CreatedAt = time.UnixMilli(until).UTC(), time.UnixMilli(created).UTC()
	if closed.Valid {
		t := time.UnixMilli(closed.Int64).UTC()
		p.ClosedAt = &t
	}
	if p.Status == ProvisionOpen && !now.Before(p.ValidUntil) { // computed: expired before the next prune
		p.Status = ProvisionExpired
		p.ClosedAt = &p.ValidUntil
		p.ClosedReason = ReasonExpired
	}
	return p, nil
}

func validNote(s string) bool {
	if len([]rune(s)) > MaxProvisionNote {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) && r != '\n' {
			return false
		}
	}
	return !strings.ContainsAny(s, "<>")
}

// CreateProvisionRequest stores a request after the phase 1 rules: the requester owns the group, the privacy class
// is public-content, no credits are offered, it is valid for at most 30 days, and the group has fewer than 3 open
// requests and none open for the same recipe id.
func (s *Store) CreateProvisionRequest(n NewProvisionRequest, now time.Time) (ProvisionRequest, error) {
	if !s.inGroup(n.Requester, n.Group) {
		return ProvisionRequest{}, ErrNoGroup
	}
	if !s.ownsGroup(n.Requester, n.Group) { // phase 1: the group's owner only
		return ProvisionRequest{}, ErrNotRequester
	}
	n.Note = strings.TrimSpace(n.Note)
	switch {
	case n.PrivacyClass == PrivacyPersonal:
		return ProvisionRequest{}, errors.New("privacyClass: personal needs sealed requests, which provision requests do not support yet; only public-content is accepted")
	case n.PrivacyClass != PrivacyPublicContent:
		return ProvisionRequest{}, errors.New("privacyClass: public-content")
	case n.CreditsOffered != 0:
		return ProvisionRequest{}, errors.New("creditsOffered: 0 (group traffic is free)")
	case !n.ValidUntil.After(now):
		return ProvisionRequest{}, errors.New("validUntil: a time in the future")
	case n.ValidUntil.Sub(now) > MaxProvisionValidity:
		return ProvisionRequest{}, errors.New("validUntil: at most 30 days from now")
	case n.CapacityNodes < 1 || n.CapacityNodes > MaxProvisionNodes:
		return ProvisionRequest{}, fmt.Errorf("capacity.nodes: 1 to %d", MaxProvisionNodes)
	case n.CapacityMinTPS < 0 || n.CapacityMinTPS > MaxProvisionMinTPS:
		return ProvisionRequest{}, fmt.Errorf("capacity.minTps: 0 to %d", MaxProvisionMinTPS)
	case !validNote(n.Note):
		return ProvisionRequest{}, fmt.Errorf("note: at most %d characters, no markup", MaxProvisionNote)
	case n.RecipeID == "" || n.RecipeVersion < 1 || len(n.RecipeSHA256) != 64:
		return ProvisionRequest{}, errors.New("recipe: an id, a version and its digest")
	}
	if _, err := s.ExpireProvisionRequests(now); err != nil {
		return ProvisionRequest{}, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return ProvisionRequest{}, err
	}
	defer tx.Rollback() //nolint:errcheck
	var open, same int
	if err := tx.QueryRow(`SELECT COUNT(*), COALESCE(SUM(recipe_id=?),0) FROM provision_requests WHERE group_id=? AND status='open' AND valid_until>?`,
		n.RecipeID, n.Group, now.UnixMilli()).Scan(&open, &same); err != nil {
		return ProvisionRequest{}, err
	}
	if same >= MaxOpenProvisionPerRecipe {
		return ProvisionRequest{}, fmt.Errorf("%w: this group already has an open request for %s (close it first)", ErrProvisionLimit, n.RecipeID)
	}
	if open >= MaxOpenProvisionPerGroup {
		return ProvisionRequest{}, fmt.Errorf("%w: at most %d per group", ErrProvisionLimit, MaxOpenProvisionPerGroup)
	}
	res, err := tx.Exec(`INSERT INTO provision_requests(group_id,requester_id,recipe_id,recipe_version,recipe_sha256,models,capacity_nodes,
		capacity_min_tps,privacy_class,credits_offered,note,valid_until,status,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		n.Group, n.Requester, n.RecipeID, n.RecipeVersion, n.RecipeSHA256, strings.Join(n.Models, ","), n.CapacityNodes, n.CapacityMinTPS,
		n.PrivacyClass, n.CreditsOffered, n.Note, n.ValidUntil.UnixMilli(), ProvisionOpen, now.UnixMilli())
	if err != nil {
		return ProvisionRequest{}, err
	}
	id, _ := res.LastInsertId()
	if err := tx.Commit(); err != nil {
		return ProvisionRequest{}, err
	}
	return s.provisionRequest(id, now)
}

func (s *Store) provisionRequest(id int64, now time.Time) (ProvisionRequest, error) {
	p, err := scanProvision(s.db.QueryRow(`SELECT `+provisionCols+` FROM provision_requests r JOIN owners o ON o.id=r.requester_id WHERE r.id=?`, id), now)
	if errors.Is(err, sql.ErrNoRows) {
		return ProvisionRequest{}, ErrNoProvisionRequest
	}
	return p, err
}

// inGroup: viewer owns group or is an active member of it.
func (s *Store) inGroup(viewer, group int64) bool {
	var n int
	return s.db.QueryRow(`SELECT (SELECT COUNT(*) FROM groups_ WHERE id=? AND owner_id=?) +
		(SELECT COUNT(*) FROM group_members WHERE group_id=? AND owner_id=? AND status='active')`, group, viewer, group, viewer).Scan(&n) == nil && n > 0
}

// ProvisionRequestFor returns request id to viewer: the group's owner or an active member. Anyone else gets
// ErrNoProvisionRequest, the same answer as for an unknown id.
func (s *Store) ProvisionRequestFor(viewer, id int64, now time.Time) (ProvisionRequest, error) {
	p, err := s.provisionRequest(id, now)
	if err != nil {
		return ProvisionRequest{}, err
	}
	if !s.inGroup(viewer, p.Group) {
		return ProvisionRequest{}, ErrNoProvisionRequest
	}
	return p, nil
}

// OpenProvisionRequests lists group's open requests (newest first) for viewer, the group's owner or an active member.
func (s *Store) OpenProvisionRequests(viewer, group int64, now time.Time) ([]ProvisionRequest, error) {
	if !s.inGroup(viewer, group) {
		return nil, ErrNoGroup
	}
	rows, err := s.db.Query(`SELECT `+provisionCols+` FROM provision_requests r JOIN owners o ON o.id=r.requester_id
		WHERE r.group_id=? AND r.status='open' AND r.valid_until>? ORDER BY r.id DESC`, group, now.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ProvisionRequest{}
	for rows.Next() {
		p, err := scanProvision(rows, now)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// withdrawTx withdraws the active opt-ins that where selects (a condition on provision_optins p and
// provision_requests r) and tells each device's owner: a provision-withdrawn account event and a
// provision.withdrawn outbox event per opt-in, in the same transaction. The caller wakes the event deliverer.
func withdrawTx(tx *sql.Tx, now time.Time, reason, where string, args ...any) (int, error) {
	rows, err := tx.Query(`SELECT p.request_id, r.group_id, p.owner_id, p.node_key_id FROM provision_optins p
		JOIN provision_requests r ON r.id=p.request_id WHERE p.status!='withdrawn' AND (`+where+`)`, args...)
	if err != nil {
		return 0, err
	}
	type hit struct{ req, group, owner, node int64 }
	var hits []hit
	for rows.Next() {
		var h hit
		if err := rows.Scan(&h.req, &h.group, &h.owner, &h.node); err != nil {
			rows.Close()
			return 0, err
		}
		hits = append(hits, h)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	ms := now.UnixMilli()
	for _, h := range hits {
		if _, err := tx.Exec(`UPDATE provision_optins SET status='withdrawn', withdrawn_at=?, updated_at=? WHERE request_id=? AND node_key_id=?`,
			ms, ms, h.req, h.node); err != nil {
			return 0, err
		}
		d := ProvisionEventData{Request: h.req, Group: h.group, Node: h.node, Reason: reason}
		if _, err := tx.Exec(`INSERT INTO account_events(ts,owner_id,actor,event,ip,detail) VALUES(?,?,'system','provision-withdrawn','',?)`,
			ms, h.owner, ProvisionEventDetail(d)); err != nil {
			return 0, err
		}
		if _, err := addEventTx(tx, RandomEventID(), EventProvisionWithdrawn, h.owner, now, d); err != nil {
			return 0, err
		}
	}
	return len(hits), nil
}

// CloseProvisionRequest closes an open request; actor is its requester or the group's owner. Its opt-ins are
// withdrawn with it.
func (s *Store) CloseProvisionRequest(actor, id int64, now time.Time) (ProvisionRequest, error) {
	p, err := s.ProvisionRequestFor(actor, id, now)
	if err != nil {
		return ProvisionRequest{}, err
	}
	if p.Requester != actor && !s.ownsGroup(actor, p.Group) {
		return ProvisionRequest{}, ErrNotCloser
	}
	if p.Status != ProvisionOpen {
		return ProvisionRequest{}, ErrProvisionNotOpen
	}
	return s.closeProvision(id, ReasonClosed, now)
}

// CloseRevokedProvision closes open request id because its recipe, a package it names or its signer is revoked
// (closedReason "revoked"); its opt-ins are withdrawn. ErrProvisionNotOpen when it is no longer open.
func (s *Store) CloseRevokedProvision(id int64, now time.Time) (ProvisionRequest, error) {
	return s.closeProvision(id, ReasonRevoked, now)
}

func (s *Store) closeProvision(id int64, reason string, now time.Time) (ProvisionRequest, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return ProvisionRequest{}, err
	}
	defer tx.Rollback() //nolint:errcheck
	res, err := tx.Exec(`UPDATE provision_requests SET status='closed', closed_at=?, closed_reason=? WHERE id=? AND status='open' AND valid_until>?`,
		now.UnixMilli(), reason, id, now.UnixMilli())
	if err != nil {
		return ProvisionRequest{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ProvisionRequest{}, ErrProvisionNotOpen
	}
	if _, err := withdrawTx(tx, now, reason, `p.request_id=?`, id); err != nil {
		return ProvisionRequest{}, err
	}
	if err := tx.Commit(); err != nil {
		return ProvisionRequest{}, err
	}
	return s.provisionRequest(id, now)
}

// AllOpenProvisionRequests lists every open request (for the revocation check).
func (s *Store) AllOpenProvisionRequests(now time.Time) ([]ProvisionRequest, error) {
	rows, err := s.db.Query(`SELECT `+provisionCols+` FROM provision_requests r JOIN owners o ON o.id=r.requester_id
		WHERE r.status='open' AND r.valid_until>? ORDER BY r.id`, now.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ProvisionRequest
	for rows.Next() {
		p, err := scanProvision(rows, now)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ExpireProvisionRequests writes the expired state of open requests whose validity ended and withdraws their
// opt-ins; it returns the requests it expired (for their events).
func (s *Store) ExpireProvisionRequests(now time.Time) ([]ProvisionRequest, error) {
	rows, err := s.db.Query(`SELECT `+provisionCols+` FROM provision_requests r JOIN owners o ON o.id=r.requester_id
		WHERE r.status='open' AND r.valid_until<=?`, now.UnixMilli())
	if err != nil {
		return nil, err
	}
	var due []ProvisionRequest
	for rows.Next() {
		p, err := scanProvision(rows, now)
		if err != nil {
			rows.Close()
			return nil, err
		}
		due = append(due, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(due) == 0 {
		return nil, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck
	var out []ProvisionRequest
	for _, p := range due {
		res, err := tx.Exec(`UPDATE provision_requests SET status='expired', closed_at=valid_until, closed_reason=? WHERE id=? AND status='open'`,
			ReasonExpired, p.ID)
		if err != nil {
			return nil, err
		}
		if n, _ := res.RowsAffected(); n == 1 {
			out = append(out, p)
			if _, err := withdrawTx(tx, now, ReasonExpired, `p.request_id=?`, p.ID); err != nil {
				return nil, err
			}
		}
	}
	return out, tx.Commit()
}

// OptIn offers owner's node keyID for an open request: owner is the group's owner or an active member, the key is
// an approved device of theirs. A withdrawn opt-in of the same device starts again as offered.
func (s *Store) OptIn(owner, id, keyID int64, l ProvisionLimits, now time.Time) (ProvisionOptin, error) {
	if err := l.normalize(); err != nil {
		return ProvisionOptin{}, err
	}
	p, err := s.ProvisionRequestFor(owner, id, now)
	if err != nil {
		return ProvisionOptin{}, err
	}
	if p.Status != ProvisionOpen {
		return ProvisionOptin{}, ErrProvisionNotOpen
	}
	var o int64
	var kind string
	if err := s.db.QueryRow(`SELECT owner_id, kind FROM keys WHERE id=? AND revoked_at IS NULL`, keyID).Scan(&o, &kind); err != nil || o != owner || kind != KindNode {
		return ProvisionOptin{}, ErrOptinNotYourNode
	}
	if st, err := s.ApprovalStatus(keyID); err != nil || st == ApprovalPending || st == ApprovalRejected {
		return ProvisionOptin{}, ErrOptinNotYourNode
	}
	lj, _ := json.Marshal(l)
	ms := now.UnixMilli()
	res, err := s.db.Exec(`INSERT INTO provision_optins(request_id,owner_id,node_key_id,limits,status,opted_in_at,updated_at) VALUES(?,?,?,?,?,?,?)
		ON CONFLICT(request_id,node_key_id) DO UPDATE SET owner_id=excluded.owner_id, limits=excluded.limits, status=excluded.status,
		gate_result='', opted_in_at=excluded.opted_in_at, updated_at=excluded.updated_at, withdrawn_at=NULL
		WHERE provision_optins.status='withdrawn'`, id, owner, keyID, string(lj), OptinOffered, ms, ms)
	if err != nil {
		return ProvisionOptin{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ProvisionOptin{}, ErrOptinExists
	}
	return s.optin(id, keyID)
}

// UpdateOptinLimits replaces the limits of owner's active opt-in of keyID.
func (s *Store) UpdateOptinLimits(owner, id, keyID int64, l ProvisionLimits, now time.Time) (ProvisionOptin, error) {
	if err := l.normalize(); err != nil {
		return ProvisionOptin{}, err
	}
	p, err := s.ProvisionRequestFor(owner, id, now)
	if err != nil {
		return ProvisionOptin{}, err
	}
	if p.Status != ProvisionOpen {
		return ProvisionOptin{}, ErrProvisionNotOpen
	}
	lj, _ := json.Marshal(l)
	res, err := s.db.Exec(`UPDATE provision_optins SET limits=?, updated_at=? WHERE request_id=? AND node_key_id=? AND owner_id=? AND status!='withdrawn'`,
		string(lj), now.UnixMilli(), id, keyID, owner)
	if err != nil {
		return ProvisionOptin{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ProvisionOptin{}, ErrNoOptin
	}
	return s.optin(id, keyID)
}

// WithdrawOptin withdraws owner's opt-in of keyID at once (also from a closed request: it changes nothing then).
func (s *Store) WithdrawOptin(owner, id, keyID int64, now time.Time) (ProvisionOptin, error) {
	if _, err := s.ProvisionRequestFor(owner, id, now); err != nil {
		return ProvisionOptin{}, err
	}
	ms := now.UnixMilli()
	res, err := s.db.Exec(`UPDATE provision_optins SET status='withdrawn', withdrawn_at=?, updated_at=? WHERE request_id=? AND node_key_id=? AND owner_id=? AND status!='withdrawn'`,
		ms, ms, id, keyID, owner)
	if err != nil {
		return ProvisionOptin{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ProvisionOptin{}, ErrNoOptin
	}
	return s.optin(id, keyID)
}

// withdrawMemberOptins withdraws member's opt-ins in group's requests (they left or were removed).
func withdrawMemberOptins(tx *sql.Tx, group, member int64, now time.Time) error {
	_, err := withdrawTx(tx, now, ReasonLeftGroup, `p.owner_id=? AND r.group_id=?`, member, group)
	return err
}

// withdrawKeyOptins withdraws the opt-ins of node key keyID (revoked, or its approval rejected).
func withdrawKeyOptins(tx *sql.Tx, keyID int64, now time.Time) error {
	_, err := withdrawTx(tx, now, ReasonDeviceRemoved, `p.node_key_id=?`, keyID)
	return err
}

const optinCols = `p.request_id,p.owner_id,o.name,p.node_key_id,k.name,p.limits,p.status,p.gate_result,p.opted_in_at,p.updated_at,p.withdrawn_at`

func scanOptin(sc interface{ Scan(...any) error }) (ProvisionOptin, error) {
	var x ProvisionOptin
	var lj string
	var in, up int64
	var wd sql.NullInt64
	if err := sc.Scan(&x.Request, &x.Owner, &x.OwnerName, &x.NodeKeyID, &x.Node, &lj, &x.Status, &x.GateResult, &in, &up, &wd); err != nil {
		return ProvisionOptin{}, err
	}
	_ = json.Unmarshal([]byte(lj), &x.Limits)
	x.OptedInAt, x.UpdatedAt = time.UnixMilli(in).UTC(), time.UnixMilli(up).UTC()
	if wd.Valid {
		t := time.UnixMilli(wd.Int64).UTC()
		x.WithdrawnAt = &t
	}
	return x, nil
}

func (s *Store) optin(id, keyID int64) (ProvisionOptin, error) {
	x, err := scanOptin(s.db.QueryRow(`SELECT `+optinCols+` FROM provision_optins p JOIN owners o ON o.id=p.owner_id JOIN keys k ON k.id=p.node_key_id
		WHERE p.request_id=? AND p.node_key_id=?`, id, keyID))
	if errors.Is(err, sql.ErrNoRows) {
		return ProvisionOptin{}, ErrNoOptin
	}
	return x, err
}

// ProvisionOptins lists every opt-in of request id (devices whose key was revoked count as withdrawn).
func (s *Store) ProvisionOptins(id int64) ([]ProvisionOptin, error) {
	rows, err := s.db.Query(`SELECT `+optinCols+`, k.revoked_at IS NOT NULL FROM provision_optins p JOIN owners o ON o.id=p.owner_id
		JOIN keys k ON k.id=p.node_key_id WHERE p.request_id=? ORDER BY p.opted_in_at, p.node_key_id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ProvisionOptin{}
	for rows.Next() {
		var x ProvisionOptin
		var lj string
		var in, up int64
		var wd sql.NullInt64
		var revoked bool
		if err := rows.Scan(&x.Request, &x.Owner, &x.OwnerName, &x.NodeKeyID, &x.Node, &lj, &x.Status, &x.GateResult, &in, &up, &wd, &revoked); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(lj), &x.Limits)
		x.OptedInAt, x.UpdatedAt = time.UnixMilli(in).UTC(), time.UnixMilli(up).UTC()
		if wd.Valid {
			t := time.UnixMilli(wd.Int64).UTC()
			x.WithdrawnAt = &t
		}
		if revoked && x.Status != OptinWithdrawn {
			x.Status = OptinWithdrawn
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// OptinCounts counts opts-ins by state (every state present, 0 when none).
func OptinCounts(list []ProvisionOptin) map[string]int {
	c := make(map[string]int, len(OptinStates))
	for _, s := range OptinStates {
		c[s] = 0
	}
	for _, x := range list {
		c[x.Status]++
	}
	return c
}
