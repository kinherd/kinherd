// SPDX-License-Identifier: Apache-2.0

package store

import (
	"errors"
	"fmt"
	"time"
)

const revocationSchema = `
CREATE TABLE IF NOT EXISTS revocation_lists (
  serial     INTEGER PRIMARY KEY,
  doc        TEXT NOT NULL,
  signer     TEXT NOT NULL,
  not_after  INTEGER NOT NULL,
  created_at INTEGER NOT NULL
);
`

// RevocationList is a stored, signed revocation list (docs/REVOCATION.md). Doc is canonical JSON.
type RevocationList struct {
	Serial    int64     `json:"serial"`
	Doc       string    `json:"-"`
	Signer    string    `json:"signer"`
	NotAfter  time.Time `json:"notAfter"`
	CreatedAt time.Time `json:"createdAt"`
}

// ErrRevocationSerial refuses a list whose serial is not above every stored one.
var ErrRevocationSerial = errors.New("a revocation list with this serial or a higher one is already stored")

// AddRevocationList stores a verified list. Its serial must be above every stored serial; the check and the insert
// run in one transaction, so two concurrent uploads cannot both land.
func (s *Store) AddRevocationList(l RevocationList) error { return s.AddRevocationListStep(l, 0) }

// ErrRevocationStep refuses a serial more than the allowed step above the stored top.
var ErrRevocationStep = errors.New("revocation list serial jumps too far above the stored one")

// AddRevocationListStep is AddRevocationList that also refuses, in the same transaction, a serial more than
// maxStep above the stored top (0: no cap).
func (s *Store) AddRevocationListStep(l RevocationList, maxStep int64) error {
	if l.CreatedAt.IsZero() {
		l.CreatedAt = time.Now()
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var top int64
	if err := tx.QueryRow(`SELECT COALESCE(MAX(serial),0) FROM revocation_lists`).Scan(&top); err != nil {
		return err
	}
	if l.Serial <= top {
		return ErrRevocationSerial
	}
	if maxStep > 0 && l.Serial > top+maxStep {
		return fmt.Errorf("%w: serial %d, stored %d, at most %d above", ErrRevocationStep, l.Serial, top, maxStep)
	}
	if _, err := tx.Exec(`INSERT INTO revocation_lists(serial,doc,signer,not_after,created_at) VALUES(?,?,?,?,?)`,
		l.Serial, l.Doc, l.Signer, l.NotAfter.Unix(), l.CreatedAt.UnixMilli()); err != nil {
		if isUnique(err) {
			return ErrRevocationSerial
		}
		return err
	}
	return tx.Commit()
}

// RevocationLists lists the stored lists, highest serial first, at most limit (0: all).
func (s *Store) RevocationLists(limit int) ([]RevocationList, error) {
	q := `SELECT serial,doc,signer,not_after,created_at FROM revocation_lists ORDER BY serial DESC`
	if limit > 0 {
		q += ` LIMIT ?`
	}
	args := []any{}
	if limit > 0 {
		args = append(args, limit)
	}
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RevocationList
	for rows.Next() {
		var l RevocationList
		var na, ms int64
		if err := rows.Scan(&l.Serial, &l.Doc, &l.Signer, &na, &ms); err != nil {
			return nil, err
		}
		l.NotAfter, l.CreatedAt = time.Unix(na, 0).UTC(), time.UnixMilli(ms)
		out = append(out, l)
	}
	return out, rows.Err()
}
