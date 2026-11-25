// SPDX-License-Identifier: Apache-2.0

package store

import (
	"errors"
	"time"
)

const trustSchema = `
CREATE TABLE IF NOT EXISTS trust_updates (
  serial     INTEGER PRIMARY KEY,
  prev       INTEGER NOT NULL,
  doc        TEXT NOT NULL,
  signers    TEXT NOT NULL,
  created_at INTEGER NOT NULL
);
`

// TrustUpdate is a stored, signed trust update (docs/RECIPES.md, *Rotating the publisher key*). Doc is canonical JSON.
type TrustUpdate struct {
	Serial    int64     `json:"serial"`
	Prev      int64     `json:"prev"`
	Doc       string    `json:"-"`
	Signers   string    `json:"signers"`
	CreatedAt time.Time `json:"createdAt"`
}

// ErrTrustSerialExists refuses a second update with the same serial.
var ErrTrustSerialExists = errors.New("a trust update with this serial is already stored")

// AddTrustUpdate appends a verified update. The caller has checked it follows the chain; the primary key keeps two
// concurrent uploads from both landing.
func (s *Store) AddTrustUpdate(u TrustUpdate) error {
	if u.CreatedAt.IsZero() {
		u.CreatedAt = time.Now()
	}
	_, err := s.db.Exec(`INSERT INTO trust_updates(serial,prev,doc,signers,created_at) VALUES(?,?,?,?,?)`, u.Serial, u.Prev, u.Doc, u.Signers, u.CreatedAt.UnixMilli())
	if err != nil && isUnique(err) {
		return ErrTrustSerialExists
	}
	return err
}

// TrustUpdates lists the stored chain by serial.
func (s *Store) TrustUpdates() ([]TrustUpdate, error) {
	rows, err := s.db.Query(`SELECT serial,prev,doc,signers,created_at FROM trust_updates ORDER BY serial`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TrustUpdate
	for rows.Next() {
		var u TrustUpdate
		var ms int64
		if err := rows.Scan(&u.Serial, &u.Prev, &u.Doc, &u.Signers, &ms); err != nil {
			return nil, err
		}
		u.CreatedAt = time.UnixMilli(ms)
		out = append(out, u)
	}
	return out, rows.Err()
}

// DeleteTrustUpdatesFrom deletes the stored updates with serial ≥ from (repairing a damaged chain); it returns how
// many it deleted.
func (s *Store) DeleteTrustUpdatesFrom(from int64) (int64, error) {
	r, err := s.db.Exec(`DELETE FROM trust_updates WHERE serial >= ?`, from)
	if err != nil {
		return 0, err
	}
	return r.RowsAffected()
}
