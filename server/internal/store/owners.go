// SPDX-License-Identifier: Apache-2.0

package store

import (
	"database/sql"
	"errors"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/credits"
)

// Owners are the accounts inside the hub: each owns keys, nodes, teams, listings and a wallet.
const ownerSchema = `
CREATE TABLE IF NOT EXISTS owners (
  id         INTEGER PRIMARY KEY,
  name       TEXT NOT NULL UNIQUE,
  created_at INTEGER NOT NULL
);
`

// HomeOwner is owner #1, the hub operator: the admin key and every key that existed before owners.
const HomeOwner int64 = 1

// Owner is an account inside the hub that owns keys, nodes, listings and a wallet.
type Owner struct {
	ID        int64         `json:"id"`
	Name      string        `json:"name"`
	CreatedAt time.Time     `json:"createdAt"`
	Balance   credits.Micro `json:"balance"`
	Held      credits.Micro `json:"held"`
	Keys      int           `json:"keys"`
}

// ErrOwnerExists is returned when the owner name is taken.
var ErrOwnerExists = errors.New("an owner with this name already exists")

// CreateOwner adds an owner (and its wallet).
func (s *Store) CreateOwner(name string) (Owner, error) {
	name = strings.TrimSpace(name)
	if !validName(name) {
		return Owner{}, errors.New("name: 1-64 characters from A-Z a-z 0-9 . _ -")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return Owner{}, err
	}
	defer tx.Rollback() //nolint:errcheck
	res, err := tx.Exec(`INSERT INTO owners(name,created_at) VALUES(?,?)`, name, time.Now().UnixMilli())
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return Owner{}, ErrOwnerExists
		}
		return Owner{}, err
	}
	id, _ := res.LastInsertId()
	if _, err := tx.Exec(`INSERT OR IGNORE INTO ledger_accounts(kind,owner_id) VALUES('wallet',?)`, id); err != nil {
		return Owner{}, err
	}
	if err := tx.Commit(); err != nil {
		return Owner{}, err
	}
	return s.Owner(id)
}

const ownerSelect = `SELECT o.id, o.name, o.created_at,
	COALESCE((SELECT balance FROM ledger_accounts a WHERE a.kind='wallet' AND a.owner_id=o.id),0),
	COALESCE((SELECT SUM(amount-captured) FROM holds h WHERE h.buyer_owner=o.id AND h.state='held'),0),
	(SELECT COUNT(*) FROM keys k WHERE k.owner_id=o.id AND k.revoked_at IS NULL)
	FROM owners o`

func scanOwner(row interface{ Scan(...any) error }) (Owner, error) {
	var o Owner
	var created, bal, held int64
	if err := row.Scan(&o.ID, &o.Name, &created, &bal, &held, &o.Keys); err != nil {
		return o, err
	}
	o.CreatedAt, o.Balance, o.Held = time.UnixMilli(created).UTC(), credits.Micro(bal), credits.Micro(held)
	return o, nil
}

// Owner returns one owner; sql.ErrNoRows when there is none.
func (s *Store) Owner(id int64) (Owner, error) {
	return scanOwner(s.db.QueryRow(ownerSelect+` WHERE o.id=?`, id))
}

// Owners lists every owner by id.
func (s *Store) Owners() ([]Owner, error) {
	rows, err := s.db.Query(ownerSelect + ` ORDER BY o.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Owner{}
	for rows.Next() {
		o, err := scanOwner(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

func ownerExists(tx *sql.Tx, owner int64) error {
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM owners WHERE id=?`, owner).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}
