// SPDX-License-Identifier: Apache-2.0

package store

import (
	"time"
)

const waitlistSchema = `
CREATE TABLE IF NOT EXISTS waitlist (
  id         INTEGER PRIMARY KEY,
  email      TEXT NOT NULL UNIQUE,
  name       TEXT NOT NULL DEFAULT '',
  company    TEXT NOT NULL DEFAULT '',
  use_case   TEXT NOT NULL DEFAULT '',
  ip         TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL
);`

// WaitlistEntry is one sign-up from the product website.
type WaitlistEntry struct {
	ID        int64     `json:"id"`
	Email     string    `json:"email"`
	Name      string    `json:"name"`
	Company   string    `json:"company"`
	UseCase   string    `json:"useCase"`
	IP        string    `json:"ip"`
	CreatedAt time.Time `json:"createdAt"`
}

// AddWaitlist stores a sign-up; an email already on the list is left unchanged. It reports whether a row was added.
func (s *Store) AddWaitlist(e WaitlistEntry) (bool, error) {
	res, err := s.db.Exec(`INSERT INTO waitlist(email,name,company,use_case,ip,created_at) VALUES(?,?,?,?,?,?) ON CONFLICT(email) DO NOTHING`,
		e.Email, e.Name, e.Company, e.UseCase, e.IP, time.Now().UnixMilli())
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// Waitlist returns sign-ups newest first (limit ≤ 0 = all).
func (s *Store) Waitlist(limit int) ([]WaitlistEntry, error) {
	if limit <= 0 {
		limit = -1
	}
	rows, err := s.db.Query(`SELECT id,email,name,company,use_case,ip,created_at FROM waitlist ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WaitlistEntry{}
	for rows.Next() {
		var e WaitlistEntry
		var ts int64
		if err := rows.Scan(&e.ID, &e.Email, &e.Name, &e.Company, &e.UseCase, &e.IP, &ts); err != nil {
			return nil, err
		}
		e.CreatedAt = time.UnixMilli(ts).UTC()
		out = append(out, e)
	}
	return out, rows.Err()
}
