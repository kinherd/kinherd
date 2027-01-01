// SPDX-License-Identifier: Apache-2.0

package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/base32"
	"errors"
	"strings"
	"time"
)

const pairingSchema = `
CREATE TABLE IF NOT EXISTS pairings (
  id         INTEGER PRIMARY KEY,
  code_hash  TEXT NOT NULL UNIQUE,
  name       TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  used_at    INTEGER,
  key_id     INTEGER,
  node_name  TEXT NOT NULL DEFAULT '',
  device     TEXT NOT NULL DEFAULT '',
  owner_id   INTEGER
);
`

// Pairing is a one-time code an admin hands to a new node. Only the code's hash is stored.
type Pairing struct {
	ID        int64      `json:"id"`
	Name      string     `json:"name,omitempty"`
	CreatedAt time.Time  `json:"createdAt"`
	ExpiresAt time.Time  `json:"expiresAt"`
	UsedAt    *time.Time `json:"usedAt,omitempty"`
	KeyID     int64      `json:"keyId,omitempty"`
	NodeName  string     `json:"nodeName,omitempty"`
	Device    string     `json:"device,omitempty"` // JSON of the device fingerprint sent when pairing
	Owner     int64      `json:"owner,omitempty"`  // the account that created the code (0 = the operator)
}

// Pairing errors.
var (
	ErrPairingInvalid = errors.New("pairing code unknown, expired or already used")
	ErrTooManyCodes   = errors.New("too many active pairing codes; wait for some to expire or cancel them")
)

var pairEnc = base32.StdEncoding.WithPadding(base32.NoPadding)

// NormCode normalises user input: upper case, without spaces and dashes; it returns "" for an impossible code.
func NormCode(c string) string {
	c = strings.ToUpper(strings.NewReplacer(" ", "", "-", "", "\t", "").Replace(strings.TrimSpace(c)))
	if len(c) != 8 {
		return ""
	}
	if _, err := pairEnc.DecodeString(c); err != nil {
		return ""
	}
	return c
}

// MaxOperatorCodes is how many unused operator codes may be live at once.
const MaxOperatorCodes = 50

// CreatePairing makes a new 8-character base32 code (40 random bits) valid for ttl. At most MaxOperatorCodes
// unused operator codes may be live at once; account codes (CreateOwnerPairing) do not count against that.
func (s *Store) CreatePairing(pepper, name string, ttl time.Duration) (Pairing, string, error) {
	return s.createPairing(pepper, name, ttl, 0, MaxOperatorCodes)
}

// CreateOwnerPairing makes a one-time code owned by an account: the node that redeems it belongs to owner. At most
// maxLive of the owner's unused codes may be live at once.
func (s *Store) CreateOwnerPairing(pepper, name string, ttl time.Duration, owner int64, maxLive int) (Pairing, string, error) {
	if owner <= 0 {
		return Pairing{}, "", errors.New("pairing owner missing")
	}
	return s.createPairing(pepper, name, ttl, owner, maxLive)
}

func (s *Store) createPairing(pepper, name string, ttl time.Duration, owner int64, maxLive int) (Pairing, string, error) {
	now := time.Now()
	var b [5]byte
	if _, err := rand.Read(b[:]); err != nil {
		return Pairing{}, "", err
	}
	code := pairEnc.EncodeToString(b[:])
	p := Pairing{Name: name, Owner: owner, CreatedAt: now.UTC().Truncate(time.Millisecond), ExpiresAt: now.Add(ttl).UTC().Truncate(time.Millisecond)}
	var ownerArg any
	if owner > 0 {
		ownerArg = owner
	}
	// the count and the insert are one statement, so concurrent requests cannot pass the limit together
	res, err := s.db.Exec(`INSERT INTO pairings(code_hash,name,created_at,expires_at,owner_id)
		SELECT ?,?,?,?,? WHERE (SELECT COUNT(*) FROM pairings WHERE used_at IS NULL AND expires_at > ? AND COALESCE(owner_id,0)=?) < ?`,
		Hash(pepper, "pair:"+code), name, p.CreatedAt.UnixMilli(), p.ExpiresAt.UnixMilli(), ownerArg, now.UnixMilli(), owner, maxLive)
	if err != nil {
		return Pairing{}, "", err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return Pairing{}, "", ErrTooManyCodes
	}
	p.ID, _ = res.LastInsertId()
	return p, code, nil
}

// ClaimPairing marks code used (once, atomically, only while it has not expired) and returns the pairing.
func (s *Store) ClaimPairing(pepper, code string) (Pairing, error) {
	code = NormCode(code)
	if code == "" {
		return Pairing{}, ErrPairingInvalid
	}
	now := time.Now().UnixMilli()
	h := Hash(pepper, "pair:"+code)
	res, err := s.db.Exec(`UPDATE pairings SET used_at=? WHERE code_hash=? AND used_at IS NULL AND expires_at > ?`, now, h, now)
	if err != nil {
		return Pairing{}, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return Pairing{}, ErrPairingInvalid
	}
	return s.pairingWhere(`code_hash=?`, h)
}

// UnclaimPairing gives a claimed code back when the pairing it was claimed for was refused (device limit, a
// disabled account, a failed key write): the code stays usable until it expires. A code that produced a key stays used.
func (s *Store) UnclaimPairing(id int64) error {
	_, err := s.db.Exec(`UPDATE pairings SET used_at=NULL WHERE id=? AND key_id IS NULL`, id)
	return err
}

// CompletePairing records which key and node a claimed pairing produced.
func (s *Store) CompletePairing(id, keyID int64, nodeName, device string) error {
	_, err := s.db.Exec(`UPDATE pairings SET key_id=?, node_name=?, device=? WHERE id=?`, keyID, nodeName, device, id)
	return err
}

// CancelPairing expires an unused code at once.
func (s *Store) CancelPairing(id int64) error {
	res, err := s.db.Exec(`UPDATE pairings SET expires_at=? WHERE id=? AND used_at IS NULL AND expires_at > ?`, time.Now().UnixMilli(), id,
		time.Now().UnixMilli())
	return oneRow(res, err)
}

// CancelOwnerPairing expires an unused code of owner at once; another account's code is sql.ErrNoRows.
func (s *Store) CancelOwnerPairing(owner, id int64) error {
	now := time.Now().UnixMilli()
	res, err := s.db.Exec(`UPDATE pairings SET expires_at=? WHERE id=? AND owner_id=? AND used_at IS NULL AND expires_at > ?`, now, id, owner, now)
	return oneRow(res, err)
}

// OwnerLivePairings lists owner's unused, unexpired codes (newest first). Only the account's own codes, never the
// operator's or another account's.
func (s *Store) OwnerLivePairings(owner int64) ([]Pairing, error) {
	rows, err := s.db.Query(`SELECT `+pairingCols+` FROM pairings WHERE owner_id=? AND used_at IS NULL AND expires_at > ? ORDER BY id DESC`,
		owner, time.Now().UnixMilli())
	if err != nil {
		return nil, err
	}
	return scanPairings(rows)
}

func oneRow(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return sql.ErrNoRows
	}
	return nil
}

const pairingCols = `id,name,created_at,expires_at,used_at,key_id,node_name,device,owner_id`

func (s *Store) pairingWhere(where string, args ...any) (Pairing, error) {
	rows, err := s.db.Query(`SELECT `+pairingCols+` FROM pairings WHERE `+where, args...)
	if err != nil {
		return Pairing{}, err
	}
	ps, err := scanPairings(rows)
	if err != nil {
		return Pairing{}, err
	}
	if len(ps) == 0 {
		return Pairing{}, sql.ErrNoRows
	}
	return ps[0], nil
}

func scanPairings(rows *sql.Rows) ([]Pairing, error) {
	defer rows.Close()
	var out []Pairing
	for rows.Next() {
		var p Pairing
		var created, expires int64
		var used, key, owner sql.NullInt64
		if err := rows.Scan(&p.ID, &p.Name, &created, &expires, &used, &key, &p.NodeName, &p.Device, &owner); err != nil {
			return nil, err
		}
		p.CreatedAt, p.ExpiresAt = time.UnixMilli(created).UTC(), time.UnixMilli(expires).UTC()
		if used.Valid {
			t := time.UnixMilli(used.Int64).UTC()
			p.UsedAt = &t
		}
		p.KeyID, p.Owner = key.Int64, owner.Int64
		out = append(out, p)
	}
	return out, rows.Err()
}

// Pairings lists recent pairings (newest first): live codes and those used or expired in the last 7 days.
func (s *Store) Pairings() ([]Pairing, error) {
	rows, err := s.db.Query(`SELECT `+pairingCols+` FROM pairings
		WHERE created_at > ? ORDER BY id DESC LIMIT 200`, time.Now().Add(-7*24*time.Hour).UnixMilli())
	if err != nil {
		return nil, err
	}
	return scanPairings(rows)
}

// PairingByID loads one pairing.
func (s *Store) PairingByID(id int64) (Pairing, error) { return s.pairingWhere(`id=?`, id) }

// KeyNameFree reports whether no active key has name.
func (s *Store) KeyNameFree(name string) bool {
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM keys WHERE name=? AND revoked_at IS NULL`, name).Scan(&n)
	return n == 0
}
