// SPDX-License-Identifier: Apache-2.0

package store

import (
	"database/sql"
	"errors"
)

// Meta / SetMeta read and write a hub setting (e.g. the platform fee set at runtime).
func (s *Store) Meta(k string) string { return s.meta(k) }

// SetMeta stores a hub setting.
func (s *Store) SetMeta(k, v string) error {
	_, err := s.db.Exec(`INSERT INTO meta(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, k, v)
	return err
}

// EnsureMeta stores v under k unless k already has a value, and returns the stored value (the first writer wins).
func (s *Store) EnsureMeta(k, v string) (string, error) {
	if _, err := s.db.Exec(`INSERT INTO meta(k,v) VALUES(?,?) ON CONFLICT(k) DO NOTHING`, k, v); err != nil {
		return "", err
	}
	var got string
	err := s.db.QueryRow(`SELECT v FROM meta WHERE k=?`, k).Scan(&got)
	return got, err
}

// LookupMeta reads a hub setting, telling a missing row from a read error.
func (s *Store) LookupMeta(k string) (v string, found bool, err error) {
	err = s.db.QueryRow(`SELECT v FROM meta WHERE k=?`, k).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return v, err == nil, err
}

// DeleteMeta removes a hub setting.
func (s *Store) DeleteMeta(k string) error {
	_, err := s.db.Exec(`DELETE FROM meta WHERE k=?`, k)
	return err
}

func (s *Store) meta(k string) string {
	var v string
	_ = s.db.QueryRow(`SELECT v FROM meta WHERE k=?`, k).Scan(&v)
	return v
}

func (s *Store) setMeta(tx *sql.Tx, k, v string) error {
	_, err := tx.Exec(`INSERT INTO meta(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, k, v)
	return err
}
