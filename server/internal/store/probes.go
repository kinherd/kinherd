// SPDX-License-Identifier: Apache-2.0

package store

import (
	"errors"
	"time"
)

// Device probes (docs/DEVICE_PROBE.md): the latest sanitised probe of each node, keyed by the node's name (its
// key's name). Only the probe as sanitised by internal/probe is stored, with the hub's receive time truncated to
// the hour; a probe is deleted with its node key.
const probeSchema = `
CREATE TABLE IF NOT EXISTS node_probes (
  node         TEXT PRIMARY KEY,
  key_id       INTEGER NOT NULL,
  probe        TEXT NOT NULL,
  class_key    TEXT NOT NULL DEFAULT '',
  excluded     INTEGER NOT NULL DEFAULT 0,
  received_at  INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS node_probes_class ON node_probes(class_key);
`

// StoredProbe is one node's latest probe.
type StoredProbe struct {
	Node       string    `json:"node"`
	KeyID      int64     `json:"-"`
	Owner      int64     `json:"owner"`
	Probe      []byte    `json:"-"` // sanitised JSON
	ClassKey   string    `json:"-"`
	Excluded   bool      `json:"excluded"` // container / VM: not aggregated
	ReceivedAt time.Time `json:"receivedAt"`
	Approved   bool      `json:"-"` // the node key is approved (or needed no approval)
}

// PutProbe stores (replacing) the latest probe of node. at is truncated to the hour.
func (s *Store) PutProbe(node string, keyID int64, sanitised []byte, classKey string, excluded bool, at time.Time) error {
	if node == "" || len(sanitised) == 0 {
		return errors.New("probe: node and probe are required")
	}
	_, err := s.db.Exec(`INSERT INTO node_probes(node,key_id,probe,class_key,excluded,received_at) VALUES(?,?,?,?,?,?)
		ON CONFLICT(node) DO UPDATE SET key_id=excluded.key_id, probe=excluded.probe, class_key=excluded.class_key,
		  excluded=excluded.excluded, received_at=excluded.received_at`,
		node, keyID, string(sanitised), classKey, excluded, at.UTC().Truncate(time.Hour).UnixMilli())
	return err
}

const probeSelect = `SELECT p.node,p.key_id,COALESCE(k.owner_id,0),p.probe,p.class_key,p.excluded,p.received_at,
	  (a.status IS NULL OR a.status='approved')
	FROM node_probes p
	JOIN keys k ON k.id=p.key_id AND k.revoked_at IS NULL
	LEFT JOIN node_approvals a ON a.key_id=p.key_id`

func scanProbe(row interface{ Scan(...any) error }) (StoredProbe, error) {
	var sp StoredProbe
	var pr string
	var at int64
	if err := row.Scan(&sp.Node, &sp.KeyID, &sp.Owner, &pr, &sp.ClassKey, &sp.Excluded, &at, &sp.Approved); err != nil {
		return sp, err
	}
	sp.Probe, sp.ReceivedAt = []byte(pr), time.UnixMilli(at).UTC()
	return sp, nil
}

// ProbeOf is node's latest probe; sql.ErrNoRows when there is none or its key is revoked.
func (s *Store) ProbeOf(node string) (StoredProbe, error) {
	return scanProbe(s.db.QueryRow(probeSelect+` WHERE p.node=?`, node))
}

// Probes lists the stored probes of active keys received since (zero: all), newest first.
func (s *Store) Probes(since time.Time) ([]StoredProbe, error) {
	rows, err := s.db.Query(probeSelect+` WHERE p.received_at>=? ORDER BY p.received_at DESC, p.node`, since.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []StoredProbe{}
	for rows.Next() {
		sp, err := scanProbe(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sp)
	}
	return out, rows.Err()
}

// DeleteProbe removes node's probe.
func (s *Store) DeleteProbe(node string) error {
	_, err := s.db.Exec(`DELETE FROM node_probes WHERE node=?`, node)
	return err
}
