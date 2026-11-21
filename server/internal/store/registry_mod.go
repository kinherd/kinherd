// SPDX-License-Identifier: Apache-2.0

package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Registry moderation (docs/DEVICE_PROBE.md, "Public benchmark registry"): a moderator hides single results or
// excludes every submission of a node; neither is deleted, both are left out of the aggregates and of every public
// answer, and every action is logged in registry_moderation (and in the audit log by the server).
const registryModSchema = `
CREATE TABLE IF NOT EXISTS registry_excluded (
  node      TEXT NOT NULL,
  owner_id  INTEGER NOT NULL,
  reason    TEXT NOT NULL DEFAULT '',
  at        INTEGER NOT NULL,
  PRIMARY KEY (node, owner_id)
);

CREATE TABLE IF NOT EXISTS registry_moderation (
  id        INTEGER PRIMARY KEY,
  at        INTEGER NOT NULL,
  actor     TEXT NOT NULL,
  action    TEXT NOT NULL,
  result_id INTEGER NOT NULL DEFAULT 0,
  node      TEXT NOT NULL DEFAULT '',
  owner_id  INTEGER NOT NULL DEFAULT 0,
  reason    TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS registry_moderation_at ON registry_moderation(at);
`

// Moderation actions.
const (
	ModHide    = "hide"
	ModUnhide  = "unhide"
	ModExclude = "exclude-node"
	ModInclude = "include-node"
	ModTrust   = "trust-owner"
	ModUntrust = "untrust-owner"
)

// ModAction is one logged moderation action.
type ModAction struct {
	ID       int64     `json:"id"`
	At       time.Time `json:"at"`
	Actor    string    `json:"actor"`
	Action   string    `json:"action"`
	ResultID int64     `json:"resultId,omitempty"`
	Node     string    `json:"node,omitempty"`
	Owner    int64     `json:"owner,omitempty"`
	Reason   string    `json:"reason,omitempty"`
}

// ExcludedNode is a node whose registry submissions are excluded.
type ExcludedNode struct {
	Node   string    `json:"node"`
	Owner  int64     `json:"owner"`
	Reason string    `json:"reason,omitempty"`
	At     time.Time `json:"at"`
}

// ErrNoResult: no result with that id.
var ErrNoResult = errors.New("no such result")

func cleanReason(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 500 {
		s = s[:500]
	}
	return s
}

func logMod(tx *sql.Tx, a ModAction) (ModAction, error) {
	a.At = time.Now().UTC()
	res, err := tx.Exec(`INSERT INTO registry_moderation(at,actor,action,result_id,node,owner_id,reason) VALUES(?,?,?,?,?,?,?)`,
		a.At.UnixMilli(), a.Actor, a.Action, a.ResultID, a.Node, a.Owner, a.Reason)
	if err != nil {
		return a, err
	}
	a.ID, _ = res.LastInsertId()
	return a, nil
}

// SetResultHidden hides (or shows again) one result and logs the action.
func (s *Store) SetResultHidden(id int64, hidden bool, actor, reason string) (ModAction, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return ModAction{}, err
	}
	defer tx.Rollback() //nolint:errcheck
	var node string
	var owner int64
	if err := tx.QueryRow(`SELECT submitted_by, owner_id FROM results WHERE id=?`, id).Scan(&node, &owner); errors.Is(err, sql.ErrNoRows) {
		return ModAction{}, ErrNoResult
	} else if err != nil {
		return ModAction{}, err
	}
	if _, err := tx.Exec(`UPDATE results SET hidden=? WHERE id=?`, hidden, id); err != nil {
		return ModAction{}, err
	}
	act := ModUnhide
	if hidden {
		act = ModHide
	}
	a, err := logMod(tx, ModAction{Actor: actor, Action: act, ResultID: id, Node: node, Owner: owner, Reason: cleanReason(reason)})
	if err != nil {
		return a, err
	}
	return a, tx.Commit()
}

// SetNodeExcluded excludes (or includes again) every automatic submission of node (of owner) and logs the action.
// Excluded nodes keep submitting; their results are stored but never aggregated or public.
func (s *Store) SetNodeExcluded(node string, owner int64, excluded bool, actor, reason string) (ModAction, error) {
	node = strings.TrimSpace(node)
	if node == "" || len(node) > 128 || owner <= 0 {
		return ModAction{}, errors.New("node and owner are required")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return ModAction{}, err
	}
	defer tx.Rollback() //nolint:errcheck
	reason = cleanReason(reason)
	act := ModInclude
	if excluded {
		act = ModExclude
		_, err = tx.Exec(`INSERT INTO registry_excluded(node,owner_id,reason,at) VALUES(?,?,?,?)
			ON CONFLICT(node,owner_id) DO UPDATE SET reason=excluded.reason`, node, owner, reason, time.Now().UnixMilli())
	} else {
		_, err = tx.Exec(`DELETE FROM registry_excluded WHERE node=? AND owner_id=?`, node, owner)
	}
	if err != nil {
		return ModAction{}, err
	}
	a, err := logMod(tx, ModAction{Actor: actor, Action: act, Node: node, Owner: owner, Reason: reason})
	if err != nil {
		return a, err
	}
	return a, tx.Commit()
}

// RegistryOwner is an owner as the registry moderation sees it.
type RegistryOwner struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"createdAt"`
	Trusted   bool      `json:"registryTrusted"`
	Account   string    `json:"account,omitempty"` // users.status ("" without an account: an operator-created owner)
	Results   int       `json:"results"`
}

// ErrNoOwner: no owner with that id (or the operator, who is always trusted).
var ErrNoOwner = errors.New("no such owner")

// SetRegistryTrusted flags (or unflags) an owner as registry-trusted and logs the action. Only flagged owners, old
// enough and with old enough node keys, count toward the public registry's k.
func (s *Store) SetRegistryTrusted(owner int64, trusted bool, actor, reason string) (ModAction, error) {
	if owner <= HomeOwner {
		return ModAction{}, ErrNoOwner
	}
	tx, err := s.db.Begin()
	if err != nil {
		return ModAction{}, err
	}
	defer tx.Rollback() //nolint:errcheck
	res, err := tx.Exec(`UPDATE owners SET registry_trusted=? WHERE id=?`, trusted, owner)
	if err != nil {
		return ModAction{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ModAction{}, ErrNoOwner
	}
	act := ModUntrust
	if trusted {
		act = ModTrust
	}
	a, err := logMod(tx, ModAction{Actor: actor, Action: act, Owner: owner, Reason: cleanReason(reason)})
	if err != nil {
		return a, err
	}
	return a, tx.Commit()
}

// RegistryOwners lists the owners other than the operator that are flagged or have registry results.
func (s *Store) RegistryOwners() ([]RegistryOwner, error) {
	rows, err := s.db.Query(`SELECT o.id,o.name,o.created_at,o.registry_trusted,COALESCE(u.status,''),
		(SELECT COUNT(*) FROM results r WHERE r.owner_id=o.id)
		FROM owners o LEFT JOIN users u ON u.owner_id=o.id
		WHERE o.id!=? AND (o.registry_trusted=1 OR EXISTS (SELECT 1 FROM results r WHERE r.owner_id=o.id))
		ORDER BY o.registry_trusted DESC, o.name`, HomeOwner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []RegistryOwner{}
	for rows.Next() {
		var o RegistryOwner
		var at int64
		if err := rows.Scan(&o.ID, &o.Name, &at, &o.Trusted, &o.Account, &o.Results); err != nil {
			return nil, err
		}
		o.CreatedAt = time.UnixMilli(at).UTC()
		out = append(out, o)
	}
	return out, rows.Err()
}

// ExcludedNodes lists the excluded nodes, newest first.
func (s *Store) ExcludedNodes() ([]ExcludedNode, error) {
	rows, err := s.db.Query(`SELECT node,owner_id,reason,at FROM registry_excluded ORDER BY at DESC, node`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ExcludedNode{}
	for rows.Next() {
		var e ExcludedNode
		var at int64
		if err := rows.Scan(&e.Node, &e.Owner, &e.Reason, &at); err != nil {
			return nil, err
		}
		e.At = time.UnixMilli(at).UTC()
		out = append(out, e)
	}
	return out, rows.Err()
}

// ModerationLog lists the latest moderation actions, newest first.
func (s *Store) ModerationLog(limit int) ([]ModAction, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	rows, err := s.db.Query(`SELECT id,at,actor,action,result_id,node,owner_id,reason FROM registry_moderation ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ModAction{}
	for rows.Next() {
		var a ModAction
		var at int64
		if err := rows.Scan(&a.ID, &at, &a.Actor, &a.Action, &a.ResultID, &a.Node, &a.Owner, &a.Reason); err != nil {
			return nil, err
		}
		a.At = time.UnixMilli(at).UTC()
		out = append(out, a)
	}
	return out, rows.Err()
}

// migrateRegistry attributes results filed before owners were recorded (once): an automatic result belongs to the
// node key of its submitter's name that was live when the result was filed (created before, not yet revoked);
// a result no key matches becomes unattributed (owner 0): never aggregated, never public, never the operator's.
// Device rows get their provenance from the results that filed them (seed, operator manual results).
func migrateRegistry(db *sql.DB) error {
	var done string
	_ = db.QueryRow(`SELECT v FROM meta WHERE k='registry_backfill_v2'`).Scan(&done)
	if done != "" {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	const match = `FROM keys k WHERE k.name=results.submitted_by AND k.kind='node' AND k.created_at<=results.created_at
		AND (k.revoked_at IS NULL OR k.revoked_at>=results.created_at) ORDER BY k.created_at DESC, k.id DESC LIMIT 1`
	for _, q := range []string{
		`UPDATE results SET via='seed' WHERE submitted_by='seed' AND source='manual'`,
		`UPDATE results SET owner_id=COALESCE((SELECT k.owner_id ` + match + `),0), key_id=COALESCE((SELECT k.id ` + match + `),0)
			WHERE source='auto' AND key_id=0`,
		`UPDATE devices SET provenance='seed' WHERE id IN (SELECT device_id FROM results WHERE submitted_by='seed' AND source='manual')`,
		`UPDATE devices SET provenance='operator' WHERE provenance='node' AND id IN (SELECT device_id FROM results WHERE source='manual')`,
		`INSERT INTO meta(k,v) VALUES('registry_backfill_v2','1') ON CONFLICT(k) DO UPDATE SET v=excluded.v`,
	} {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// migrateRecipeOwners attributes recipe statuses reported before their owner was recorded (once): the owner of the
// node's key name when every key of that name belongs to one owner, else unattributed (0). Device rows that only
// another owner's recipe statuses filed were marked operator rows then; they go back to node rows, so they are
// neither public nor shown to other owners. Rows the seed or the operator also filed stay.
func migrateRecipeOwners(db *sql.DB) error {
	var done int
	if err := db.QueryRow(`SELECT COUNT(*) FROM meta WHERE k='migrate.recipe_owners'`).Scan(&done); err != nil || done > 0 {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	for _, q := range []string{
		`UPDATE recipe_status SET owner_id=` + fmt.Sprintf(ownerOfName, "recipe_status.node") + ` WHERE owner_id=0`,
		`UPDATE devices SET provenance='node' WHERE provenance='operator'
			AND id IN (SELECT device_id FROM recipe_status WHERE device_id IS NOT NULL AND owner_id NOT IN (0,1))
			AND id NOT IN (SELECT device_id FROM recipe_status WHERE device_id IS NOT NULL AND owner_id IN (0,1))
			AND id NOT IN (SELECT device_id FROM results WHERE owner_id=1 AND key_id=0)`,
		`INSERT INTO meta(k,v) VALUES('migrate.recipe_owners','1')`,
	} {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	return tx.Commit()
}
