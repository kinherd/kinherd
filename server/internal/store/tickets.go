// SPDX-License-Identifier: Apache-2.0

package store

import (
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"kinherd.dev/hub/server/ticket"
)

// Direct connections (docs/DIRECT.md): the hub's Ed25519 ticket keys and the tickets it issued, so the usage
// nodes report can be matched to a key exactly once.
const ticketSchema = `
CREATE TABLE IF NOT EXISTS ticket_keys (
  id         INTEGER PRIMARY KEY,
  key_id     TEXT NOT NULL UNIQUE,
  seed       TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  retired_at INTEGER
);

CREATE TABLE IF NOT EXISTS direct_tickets (
  jti         TEXT PRIMARY KEY,
  key_id      INTEGER NOT NULL,
  key_name    TEXT NOT NULL,
  node        TEXT NOT NULL,
  model       TEXT NOT NULL,
  version     TEXT NOT NULL DEFAULT '',
  issued_at   INTEGER NOT NULL,
  expires_at  INTEGER NOT NULL,
  reported_at INTEGER
);
CREATE INDEX IF NOT EXISTS direct_tickets_issued ON direct_tickets(issued_at);

CREATE TABLE IF NOT EXISTS direct_uses (
  jti TEXT NOT NULL,
  seq INTEGER NOT NULL,
  at  INTEGER NOT NULL,
  PRIMARY KEY (jti, seq)
);
`

// TicketKey is one ticket signing key. Retired keys are kept so nodes may still accept their last tickets.
type TicketKey struct {
	KeyID     string
	Private   ed25519.PrivateKey
	CreatedAt time.Time
	RetiredAt *time.Time
}

// Public returns the raw public key.
func (k TicketKey) Public() ed25519.PublicKey { return k.Private.Public().(ed25519.PublicKey) }

// TicketKeys returns the active key first, then keys retired after since (newest first).
func (s *Store) TicketKeys(since time.Time) ([]TicketKey, error) {
	rows, err := s.db.Query(`SELECT key_id, seed, created_at, retired_at FROM ticket_keys
		WHERE retired_at IS NULL OR retired_at >= ? ORDER BY (retired_at IS NOT NULL), created_at DESC, id DESC`, since.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TicketKey
	for rows.Next() {
		var k TicketKey
		var seed string
		var created int64
		var retired sql.NullInt64
		if err := rows.Scan(&k.KeyID, &seed, &created, &retired); err != nil {
			return nil, err
		}
		b, err := hex.DecodeString(seed)
		if err != nil || len(b) != ed25519.SeedSize {
			return nil, fmt.Errorf("ticket key %s: bad seed", k.KeyID)
		}
		k.Private = ed25519.NewKeyFromSeed(b)
		k.CreatedAt = time.UnixMilli(created).UTC()
		if retired.Valid {
			t := time.UnixMilli(retired.Int64).UTC()
			k.RetiredAt = &t
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

func newTicketKey(tx *sql.Tx, now time.Time) error {
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		return err
	}
	pub := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
	_, err := tx.Exec(`INSERT INTO ticket_keys(key_id, seed, created_at) VALUES(?,?,?)`, ticket.KeyID(pub), hex.EncodeToString(seed), now.UnixMilli())
	return err
}

// EnsureTicketKey creates the first ticket key when there is no active one.
func (s *Store) EnsureTicketKey() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM ticket_keys WHERE retired_at IS NULL`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	if err := newTicketKey(tx, time.Now()); err != nil {
		return err
	}
	return tx.Commit()
}

// RotateTicketKey retires the active key and creates a new one.
func (s *Store) RotateTicketKey() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	now := time.Now()
	if _, err := tx.Exec(`UPDATE ticket_keys SET retired_at=? WHERE retired_at IS NULL`, now.UnixMilli()); err != nil {
		return err
	}
	if err := newTicketKey(tx, now); err != nil {
		return err
	}
	return tx.Commit()
}

// IssuedTicket is a ticket the hub handed out.
type IssuedTicket struct {
	Jti, KeyName, Node, Model, Version string
	KeyID                              int64
	IssuedAt, ExpiresAt                time.Time
	Price                              int64 // agreed price per use, micro-credits (0 = free)
	Listing                            int64
	Uses                               int    // requests it is good for (1 = single use)
	Rpk                                string // receipt public key in the ticket (base64 Ed25519; "" = no receipts)
}

// RecordTickets stores issued tickets.
func (s *Store) RecordTickets(ts []IssuedTicket) error {
	if len(ts) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	for _, t := range ts {
		if _, err := tx.Exec(`INSERT INTO direct_tickets(jti,key_id,key_name,node,model,version,issued_at,expires_at,price,listing_id,uses,rpk)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, t.Jti, t.KeyID, t.KeyName, t.Node, t.Model, t.Version, t.IssuedAt.Unix(), t.ExpiresAt.Unix(), t.Price, t.Listing,
			max(t.Uses, 1), t.Rpk); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ErrTicketUnknown: no ticket with that jti was issued to that node for that model, the use number is outside
// 1 … uses, or that use was reported before.
var ErrTicketUnknown = errors.New("unknown ticket or already reported use")

// ClaimTicket claims use 1 of a ticket (single-use reports without "seq").
func (s *Store) ClaimTicket(jti, node, model string, now time.Time) (IssuedTicket, error) {
	return s.ClaimUse(jti, node, model, 1, now)
}

// ClaimUse records use seq of the ticket jti issued to node for model, exactly once, and returns the ticket.
func (s *Store) ClaimUse(jti, node, model string, seq int, now time.Time) (IssuedTicket, error) {
	t := IssuedTicket{Jti: jti}
	var issued, exp int64
	err := s.db.QueryRow(`SELECT key_id, key_name, node, model, version, issued_at, expires_at, price, listing_id, uses, rpk
		FROM direct_tickets WHERE jti=? AND node=? AND model=?`, jti, node, model).
		Scan(&t.KeyID, &t.KeyName, &t.Node, &t.Model, &t.Version, &issued, &exp, &t.Price, &t.Listing, &t.Uses, &t.Rpk)
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrTicketUnknown
	}
	if err != nil {
		return t, err
	}
	if seq < 1 || seq > t.Uses {
		return t, ErrTicketUnknown
	}
	res, err := s.db.Exec(`INSERT OR IGNORE INTO direct_uses(jti,seq,at) VALUES(?,?,?)`, jti, seq, now.UnixMilli())
	if err != nil {
		return t, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return t, ErrTicketUnknown
	}
	_, _ = s.db.Exec(`UPDATE direct_tickets SET reported_at=? WHERE jti=?`, now.UnixMilli(), jti)
	t.IssuedAt, t.ExpiresAt = time.Unix(issued, 0).UTC(), time.Unix(exp, 0).UTC()
	return t, nil
}

// PruneTickets deletes issued tickets older than before.
func (s *Store) PruneTickets(before time.Time) (int64, error) {
	if _, err := s.db.Exec(`DELETE FROM direct_uses WHERE at<?`, before.UnixMilli()); err != nil {
		return 0, err
	}
	res, err := s.db.Exec(`DELETE FROM direct_tickets WHERE issued_at<?`, before.Unix())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
