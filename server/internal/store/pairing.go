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
  device     TEXT NOT NULL DEFAULT ''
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

// CreatePairing makes a new 8-character base32 code (40 random bits) valid for ttl. At most 50 unused codes may
// be live at once.
func (s *Store) CreatePairing(pepper, name string, ttl time.Duration) (Pairing, string, error) {
	now := time.Now()
	var live int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM pairings WHERE used_at IS NULL AND expires_at > ?`, now.UnixMilli()).Scan(&live)
	if live >= 50 {
		return Pairing{}, "", ErrTooManyCodes
	}
	var b [5]byte
	if _, err := rand.Read(b[:]); err != nil {
		return Pairing{}, "", err
	}
	code := pairEnc.EncodeToString(b[:])
	p := Pairing{Name: name, CreatedAt: now.UTC().Truncate(time.Millisecond), ExpiresAt: now.Add(ttl).UTC().Truncate(time.Millisecond)}
	res, err := s.db.Exec(`INSERT INTO pairings(code_hash,name,created_at,expires_at) VALUES(?,?,?,?)`, Hash(pepper, "pair:"+code), name,
		p.CreatedAt.UnixMilli(), p.ExpiresAt.UnixMilli())
	if err != nil {
		return Pairing{}, "", err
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

// CompletePairing records which key and node a claimed pairing produced.
func (s *Store) CompletePairing(id, keyID int64, nodeName, device string) error {
	_, err := s.db.Exec(`UPDATE pairings SET key_id=?, node_name=?, device=? WHERE id=?`, keyID, nodeName, device, id)
	return err
}

// CancelPairing expires an unused code at once.
func (s *Store) CancelPairing(id int64) error {
	res, err := s.db.Exec(`UPDATE pairings SET expires_at=? WHERE id=? AND used_at IS NULL AND expires_at > ?`, time.Now().UnixMilli(), id,
		time.Now().UnixMilli())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return sql.ErrNoRows
	}
	return nil
}

func (s *Store) pairingWhere(where string, args ...any) (Pairing, error) {
	rows, err := s.db.Query(`SELECT id,name,created_at,expires_at,used_at,key_id,node_name,device FROM pairings WHERE `+where, args...)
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
		var used, key sql.NullInt64
		if err := rows.Scan(&p.ID, &p.Name, &created, &expires, &used, &key, &p.NodeName, &p.Device); err != nil {
			return nil, err
		}
		p.CreatedAt, p.ExpiresAt = time.UnixMilli(created).UTC(), time.UnixMilli(expires).UTC()
		if used.Valid {
			t := time.UnixMilli(used.Int64).UTC()
			p.UsedAt = &t
		}
		p.KeyID = key.Int64
		out = append(out, p)
	}
	return out, rows.Err()
}

// Pairings lists recent pairings (newest first): live codes and those used or expired in the last 7 days.
func (s *Store) Pairings() ([]Pairing, error) {
	rows, err := s.db.Query(`SELECT id,name,created_at,expires_at,used_at,key_id,node_name,device FROM pairings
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
