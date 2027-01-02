// SPDX-License-Identifier: Apache-2.0

package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

const approvalSchema = `
CREATE TABLE IF NOT EXISTS node_approvals (
  key_id     INTEGER PRIMARY KEY,
  node_name  TEXT NOT NULL,
  status     TEXT NOT NULL CHECK (status IN ('pending','approved','rejected')),
  source     TEXT NOT NULL,
  device     TEXT NOT NULL DEFAULT '',
  ip         TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  decided_at INTEGER
);

CREATE TABLE IF NOT EXISTS device_auth (
  id           INTEGER PRIMARY KEY,
  device_hash  TEXT NOT NULL UNIQUE,
  user_hash    TEXT NOT NULL UNIQUE,
  name         TEXT NOT NULL DEFAULT '',
  device       TEXT NOT NULL DEFAULT '',
  ip           TEXT NOT NULL DEFAULT '',
  created_at   INTEGER NOT NULL,
  expires_at   INTEGER NOT NULL,
  interval_sec INTEGER NOT NULL,
  last_poll    INTEGER,
  status       TEXT NOT NULL CHECK (status IN ('pending','approved','denied','consumed')),
  key_id       INTEGER,
  node_name    TEXT NOT NULL DEFAULT ''
);
`

// Approval states of a node key. Keys without a row (created by an admin) count as approved.
const (
	ApprovalPending  = "pending"
	ApprovalApproved = "approved"
	ApprovalRejected = "rejected"
)

// Approval is a paired node key waiting for (or past) an admin's decision.
type Approval struct {
	KeyID     int64      `json:"keyId"`
	NodeName  string     `json:"nodeName"`
	Status    string     `json:"status"`
	Source    string     `json:"source"` // code | device
	Device    string     `json:"device,omitempty"`
	IP        string     `json:"ip,omitempty"` // first-seen address (the pairing request)
	CreatedAt time.Time  `json:"createdAt"`
	DecidedAt *time.Time `json:"decidedAt,omitempty"`
}

// addApproval records a newly paired node key with status (pending or approved).
func addApproval(x execer, a Approval) error {
	var decided any
	if a.Status != ApprovalPending {
		decided = time.Now().UnixMilli()
	}
	_, err := x.Exec(`INSERT INTO node_approvals(key_id,node_name,status,source,device,ip,created_at,decided_at) VALUES(?,?,?,?,?,?,?,?)
		ON CONFLICT(key_id) DO UPDATE SET status=excluded.status, decided_at=excluded.decided_at`,
		a.KeyID, a.NodeName, a.Status, a.Source, a.Device, a.IP, time.Now().UnixMilli(), decided)
	return err
}

// PairedKey describes a node key that pairing is about to create (see CreatePairedNodeKey).
type PairedKey struct {
	Name         string
	Status       string // ApprovalPending or ApprovalApproved
	Source       string // code | device
	Device       string // fingerprint JSON
	IP           string
	PairingID    int64 // the claimed pairing code this key redeems (source code), or 0
	DeviceAuthID int64 // the consumed device authorization request (source device), or 0
	Owner        int64 // the owning account (0 = the operator)
	// MaxNodes, for an account's node (Owner > 0), is the account's device limit, checked in the same transaction
	// as the insert: the account's slots (ownerNodeSlots) must stay below it. Ignored for the operator's nodes.
	MaxNodes int
}

// ownerNodeSlots counts the devices that hold one of owner's device slots: active node keys plus device requests
// the account approved that may still be redeemed (up to ApprovedGrace after their expiry).
func ownerNodeSlots(q queryRower, owner int64) (int, error) {
	var n int
	err := q.QueryRow(`SELECT (SELECT COUNT(*) FROM keys WHERE owner_id=? AND kind='node' AND revoked_at IS NULL)
		+ (SELECT COUNT(*) FROM device_auth WHERE owner_id=? AND status='approved' AND expires_at>?)`, owner, owner,
		time.Now().UnixMilli()-ApprovedGrace.Milliseconds()).Scan(&n)
	return n, err
}

// OwnerNodeSlots is ownerNodeSlots outside a transaction (a friendly early check; the binding one is in the
// transaction that adds the device).
func (s *Store) OwnerNodeSlots(owner int64) (int, error) { return ownerNodeSlots(s.db, owner) }

// CreatePairedNodeKey creates a paired node's key, its approval row and the link from the pairing code or device
// request to the key in one transaction: no reader can see the key, or a pairing pointing at it, before its
// approval row exists, and a failure leaves none of them behind. An account gets one only while it is on.
func (s *Store) CreatePairedNodeKey(pepper string, pk PairedKey) (Key, string, error) {
	if pk.Status != ApprovalPending && pk.Status != ApprovalApproved {
		return Key{}, "", fmt.Errorf("approval status %q", pk.Status)
	}
	nk := NewKey{Name: pk.Name, Kind: KindNode, Owner: pk.Owner}
	if err := ValidateNewKey(&nk); err != nil {
		return Key{}, "", err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return Key{}, "", err
	}
	defer func() { _ = tx.Rollback() }()
	if pk.Owner > 0 { // fails closed: an account's node without a limit given is refused
		if err := accountActive(tx, pk.Owner); err != nil {
			return Key{}, "", err
		}
		n, err := ownerNodeSlots(tx, pk.Owner)
		if err != nil {
			return Key{}, "", err
		}
		if n >= pk.MaxNodes {
			return Key{}, "", ErrNodeLimit
		}
	}
	id, secret, err := insertKey(tx, pepper, nk)
	if err != nil {
		return Key{}, "", err
	}
	if err := addApproval(tx, Approval{KeyID: id, NodeName: nk.Name, Status: pk.Status, Source: pk.Source, Device: pk.Device, IP: pk.IP}); err != nil {
		return Key{}, "", err
	}
	if pk.PairingID != 0 {
		if _, err := tx.Exec(`UPDATE pairings SET key_id=?, node_name=?, device=? WHERE id=?`, id, nk.Name, pk.Device, pk.PairingID); err != nil {
			return Key{}, "", err
		}
	}
	if pk.DeviceAuthID != 0 {
		if _, err := tx.Exec(`UPDATE device_auth SET key_id=?, node_name=? WHERE id=?`, id, nk.Name, pk.DeviceAuthID); err != nil {
			return Key{}, "", err
		}
	}
	if err := tx.Commit(); err != nil {
		return Key{}, "", err
	}
	k, err := s.KeyByID(id)
	return k, secret, err
}

// ApprovalStatus is the key's approval state. A key without a row is approved, deliberately: keys an admin
// created by hand (dashboard Keys, POST /v1/admin/keys) have none, and neither do node keys paired before node
// approval existed, which must keep working. That is safe because pairing now writes the row in the same
// transaction that creates the key (CreatePairedNodeKey), so a paired key is never visible without its row.
// Any other database error is returned, and callers must fail closed.
func (s *Store) ApprovalStatus(keyID int64) (string, error) {
	var st string
	err := s.db.QueryRow(`SELECT status FROM node_approvals WHERE key_id=?`, keyID).Scan(&st)
	if errors.Is(err, sql.ErrNoRows) {
		return ApprovalApproved, nil
	}
	if err != nil {
		return "", err
	}
	return st, nil
}

// DecideApproval approves or rejects a pending key; one that is revoked has nothing pending any more (sql.ErrNoRows).
func (s *Store) DecideApproval(keyID int64, approve bool) error {
	st := ApprovalRejected
	if approve {
		st = ApprovalApproved
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	now := time.Now()
	res, err := tx.Exec(`UPDATE node_approvals SET status=?, decided_at=? WHERE key_id=? AND status='pending'
		AND key_id IN (SELECT id FROM keys WHERE revoked_at IS NULL)`, st, now.UnixMilli(), keyID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return sql.ErrNoRows
	}
	if !approve { // provision.go: a rejected device serves no request
		if err := withdrawKeyOptins(tx, keyID, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// PendingApprovals lists the pending keys that are still active, oldest first.
func (s *Store) PendingApprovals() ([]Approval, error) {
	rows, err := s.db.Query(`SELECT a.key_id,a.node_name,a.status,a.source,a.device,a.ip,a.created_at FROM node_approvals a
		JOIN keys k ON k.id=a.key_id WHERE a.status='pending' AND k.revoked_at IS NULL ORDER BY a.created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Approval
	for rows.Next() {
		var a Approval
		var ms int64
		if err := rows.Scan(&a.KeyID, &a.NodeName, &a.Status, &a.Source, &a.Device, &a.IP, &ms); err != nil {
			return nil, err
		}
		a.CreatedAt = time.UnixMilli(ms).UTC()
		out = append(out, a)
	}
	return out, rows.Err()
}

// DeviceAuth is one device-authorization request (RFC 8628 style) from a node without a screen or camera.
type DeviceAuth struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name,omitempty"`
	Device    string    `json:"device,omitempty"`
	IP        string    `json:"ip,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	ExpiresAt time.Time `json:"expiresAt"`
	Interval  int       `json:"interval"`
	Status    string    `json:"status"`
	NodeName  string    `json:"nodeName,omitempty"`
	Owner     int64     `json:"owner,omitempty"` // the account that approved it (0 = the operator)
}

// Poll results.
const (
	PollPending  = "authorization_pending"
	PollSlowDown = "slow_down"
	PollDenied   = "access_denied"
	PollExpired  = "expired_token"
	PollApproved = "approved"
)

// ErrTooManyDeviceAuth caps the open device requests (a flood of unauthenticated requests).
var ErrTooManyDeviceAuth = errors.New("too many open device authorization requests; try again later")

// deviceAuthLast is the meta row with the newest number a device request was given: the requests of a deleted account go,
// and SQLite would give the number of the newest one again.
const deviceAuthLast = "deviceAuth.last"

// keepDeviceAuthNumber moves deviceAuthLast forward to the newest request there is, for those an older hub wrote.
func keepDeviceAuthNumber(db *sql.DB) error {
	_, err := db.Exec(`INSERT INTO meta(k,v) SELECT ?,COALESCE(MAX(id),0) FROM device_auth WHERE true
		ON CONFLICT(k) DO UPDATE SET v=excluded.v WHERE CAST(excluded.v AS INTEGER)>CAST(v AS INTEGER)`, deviceAuthLast)
	return err
}

// CreateDeviceAuth stores a request and returns it with its device code (secret, 64 hex) and user code
// (8 base32 characters, what the admin types).
func (s *Store) CreateDeviceAuth(pepper, name, device, ip string, ttl time.Duration, interval int) (DeviceAuth, string, string, error) {
	now := time.Now()
	var open int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM device_auth WHERE status='pending' AND expires_at > ?`, now.UnixMilli()).Scan(&open)
	if open >= 100 {
		return DeviceAuth{}, "", "", ErrTooManyDeviceAuth
	}
	var dc [32]byte
	var uc [5]byte
	if _, err := rand.Read(dc[:]); err != nil {
		return DeviceAuth{}, "", "", err
	}
	if _, err := rand.Read(uc[:]); err != nil {
		return DeviceAuth{}, "", "", err
	}
	deviceCode, userCode := hex.EncodeToString(dc[:]), pairEnc.EncodeToString(uc[:])
	d := DeviceAuth{Name: name, Device: device, IP: ip, CreatedAt: now.UTC().Truncate(time.Millisecond),
		ExpiresAt: now.Add(ttl).UTC().Truncate(time.Millisecond), Interval: interval, Status: "pending"}
	tx, err := s.db.Begin()
	if err != nil {
		return DeviceAuth{}, "", "", err
	}
	defer tx.Rollback() //nolint:errcheck
	if err := tx.QueryRow(`INSERT INTO meta(k,v) SELECT ?,COALESCE(MAX(id),0)+1 FROM device_auth WHERE true
		ON CONFLICT(k) DO UPDATE SET v=MAX(CAST(v AS INTEGER)+1,CAST(excluded.v AS INTEGER)) RETURNING CAST(v AS INTEGER)`, deviceAuthLast).Scan(&d.ID); err != nil {
		return DeviceAuth{}, "", "", err
	}
	if _, err := tx.Exec(`INSERT INTO device_auth(id,device_hash,user_hash,name,device,ip,created_at,expires_at,interval_sec,status)
		VALUES(?,?,?,?,?,?,?,?,?,'pending')`, d.ID, Hash(pepper, "devc:"+deviceCode), Hash(pepper, "user:"+userCode), name, device, ip,
		d.CreatedAt.UnixMilli(), d.ExpiresAt.UnixMilli(), interval); err != nil {
		return DeviceAuth{}, "", "", err
	}
	return d, deviceCode, userCode, tx.Commit()
}

const deviceAuthCols = `id,name,device,ip,created_at,expires_at,interval_sec,status,node_name,COALESCE(owner_id,0)`

func scanDeviceAuth(row *sql.Row) (DeviceAuth, int64, error) {
	var d DeviceAuth
	var c, e int64
	var lastPoll sql.NullInt64
	err := row.Scan(&d.ID, &d.Name, &d.Device, &d.IP, &c, &e, &d.Interval, &d.Status, &d.NodeName, &d.Owner, &lastPoll)
	d.CreatedAt, d.ExpiresAt = time.UnixMilli(c).UTC(), time.UnixMilli(e).UTC()
	return d, lastPoll.Int64, err
}

// DeviceAuthByUserCode finds a live (pending, unexpired) request by the code the admin typed.
func (s *Store) DeviceAuthByUserCode(pepper, userCode string) (DeviceAuth, error) {
	code := NormCode(userCode)
	if code == "" {
		return DeviceAuth{}, sql.ErrNoRows
	}
	d, _, err := scanDeviceAuth(s.db.QueryRow(`SELECT `+deviceAuthCols+`,last_poll FROM device_auth WHERE user_hash=? AND status='pending' AND expires_at > ?`,
		Hash(pepper, "user:"+code), time.Now().UnixMilli()))
	return d, err
}

// PendingDeviceAuthNamed counts the other live (pending, unexpired) requests that carry the same device name,
// so the person approving one can be warned that two devices ask under one name.
func (s *Store) PendingDeviceAuthNamed(name string, exceptID int64) int {
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM device_auth WHERE status='pending' AND expires_at > ? AND name=? AND id<>?`,
		time.Now().UnixMilli(), name, exceptID).Scan(&n)
	return n
}

// DeviceAuthByID loads a request.
func (s *Store) DeviceAuthByID(id int64) (DeviceAuth, error) {
	d, _, err := scanDeviceAuth(s.db.QueryRow(`SELECT `+deviceAuthCols+`,last_poll FROM device_auth WHERE id=?`, id))
	return d, err
}

// DecideDeviceAuth approves or denies a live pending request.
func (s *Store) DecideDeviceAuth(id int64, approve bool) error {
	st := "denied"
	if approve {
		st = "approved"
	}
	res, err := s.db.Exec(`UPDATE device_auth SET status=? WHERE id=? AND status='pending' AND expires_at > ?`, st, id, time.Now().UnixMilli())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return sql.ErrNoRows
	}
	return nil
}

// PollDeviceAuth is one token poll by the device. It enforces the polling interval (slow_down adds 5 s, up to
// 60 s) and returns the request with one of the Poll* results; an approved request is claimed (consumed) by this
// poll, so exactly one poll gets PollApproved.
func (s *Store) PollDeviceAuth(pepper, deviceCode string) (DeviceAuth, string, error) {
	now := time.Now()
	h := Hash(pepper, "devc:"+deviceCode)
	d, last, err := scanDeviceAuth(s.db.QueryRow(`SELECT `+deviceAuthCols+`,last_poll FROM device_auth WHERE device_hash=?`, h))
	if errors.Is(err, sql.ErrNoRows) {
		return d, PollExpired, nil
	}
	if err != nil {
		return d, "", err
	}
	if d.Status == "consumed" || !now.Before(d.ExpiresAt) && (d.Status != "approved" || !now.Before(d.ExpiresAt.Add(ApprovedGrace))) {
		return d, PollExpired, nil
	}
	if d.Status == "denied" {
		return d, PollDenied, nil
	}
	if last > 0 && now.Sub(time.UnixMilli(last)) < time.Duration(d.Interval)*time.Second-100*time.Millisecond {
		d.Interval = min(d.Interval+5, 60)
		_, _ = s.db.Exec(`UPDATE device_auth SET interval_sec=?, last_poll=? WHERE id=?`, d.Interval, now.UnixMilli(), d.ID)
		return d, PollSlowDown, nil
	}
	_, _ = s.db.Exec(`UPDATE device_auth SET last_poll=? WHERE id=?`, now.UnixMilli(), d.ID)
	if d.Status == "pending" {
		return d, PollPending, nil
	}
	res, err := s.db.Exec(`UPDATE device_auth SET status='consumed' WHERE id=? AND status='approved'`, d.ID)
	if err != nil {
		return d, "", err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return d, PollExpired, nil
	}
	return d, PollApproved, nil
}

// ExpireDeviceAuth moves a request's expiry (tests).
func (s *Store) ExpireDeviceAuth(id int64, at time.Time) {
	_, _ = s.db.Exec(`UPDATE device_auth SET expires_at=? WHERE id=?`, at.UnixMilli(), id)
}

// ResetDevicePoll forgets the last poll time (tests: poll again without waiting).
func (s *Store) ResetDevicePoll(id int64) {
	_, _ = s.db.Exec(`UPDATE device_auth SET last_poll=NULL WHERE id=?`, id)
}

// ApprovedGrace is how long after its expiry an approved request can still be redeemed (a device that was slow to
// poll); after that it is dead and no longer holds a device slot.
const ApprovedGrace = time.Hour

// ErrNodeLimit is returned when an account already has as many devices as its limits allow.
var ErrNodeLimit = errors.New("this account has reached its device limit; remove a device first or ask the hub operator")

// ApproveDeviceAuthFor approves a live pending request on behalf of an account: the node it pairs will belong to
// owner. Paired nodes plus requests approved but not yet redeemed (expired or not: an approved request can still be
// redeemed up to ApprovedGrace after its expiry) must stay below maxNodes; redemption checks the limit again.
func (s *Store) ApproveDeviceAuthFor(id, owner int64, maxNodes int) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	now := time.Now().UnixMilli()
	n, err := ownerNodeSlots(tx, owner)
	if err != nil {
		return err
	}
	if n >= maxNodes {
		return ErrNodeLimit
	}
	res, err := tx.Exec(`UPDATE device_auth SET status='approved', owner_id=? WHERE id=? AND status='pending' AND expires_at>?`, owner, id, now)
	if err != nil {
		return err
	}
	if k, _ := res.RowsAffected(); k != 1 {
		return sql.ErrNoRows
	}
	return tx.Commit()
}

// Replace refusals: the device to replace is already gone, or another approved request will take its name.
var (
	ErrReplaceGone    = errors.New("the device to replace is no longer active")
	ErrReplacePending = errors.New("another approved request already takes this device's name")
)

// ApproveDeviceAuthReplacing approves a live pending request for owner and revokes the account's device oldKey in
// the same transaction, so the new device takes over the old one's slot and name. It refuses (and changes nothing)
// when oldKey is no longer an active node of owner, or when another approved, not yet redeemed request with the same
// name exists (two approvals racing for one name). The slot check runs after the revoke, against maxNodes.
func (s *Store) ApproveDeviceAuthReplacing(id, owner int64, maxNodes int, oldKey int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	now := time.Now().UnixMilli()
	var active int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM keys WHERE id=? AND owner_id=? AND kind='node' AND revoked_at IS NULL`, oldKey, owner).Scan(&active); err != nil {
		return err
	}
	if active != 1 {
		return ErrReplaceGone
	}
	var other int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM device_auth WHERE owner_id=? AND status='approved' AND id<>? AND expires_at>?
		AND name=(SELECT name FROM device_auth WHERE id=?)`, owner, id, now-ApprovedGrace.Milliseconds(), id).Scan(&other); err != nil {
		return err
	}
	if other > 0 {
		return ErrReplacePending
	}
	if _, err := tx.Exec(`UPDATE keys SET enabled=0, revoked_at=? WHERE id=? AND revoked_at IS NULL`, now, oldKey); err != nil {
		return err
	}
	if err := withdrawKeyOptins(tx, oldKey, time.UnixMilli(now)); err != nil { // provision.go: the replaced device's opt-ins
		return err
	}
	if _, err := tx.Exec(`DELETE FROM node_probes WHERE key_id=?`, oldKey); err != nil {
		return err
	}
	n, err := ownerNodeSlots(tx, owner)
	if err != nil {
		return err
	}
	if n >= maxNodes {
		return ErrNodeLimit
	}
	res, err := tx.Exec(`UPDATE device_auth SET status='approved', owner_id=? WHERE id=? AND status='pending' AND expires_at>?`, owner, id, now)
	if err != nil {
		return err
	}
	if k, _ := res.RowsAffected(); k != 1 {
		return sql.ErrNoRows
	}
	return tx.Commit()
}
