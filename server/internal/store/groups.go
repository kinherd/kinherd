// SPDX-License-Identifier: Apache-2.0

package store

import (
	"database/sql"
	"errors"
	"path"
	"strings"
	"time"
)

// Trusted groups (docs/GROUPS.md): an account creates a group, invites other accounts by handle, and shares some
// of its devices (optionally only some models) with the group's members. A member's key that opted in ("shared")
// may then run on those devices, after the member's own devices. No credits, no market: the marketplace for
// strangers stays off.
const groupSchema = `
CREATE TABLE IF NOT EXISTS groups_ (
  id         INTEGER PRIMARY KEY,
  owner_id   INTEGER NOT NULL REFERENCES owners(id),
  name       TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  UNIQUE (owner_id, name)
);

CREATE TABLE IF NOT EXISTS group_members (
  group_id   INTEGER NOT NULL REFERENCES groups_(id) ON DELETE CASCADE,
  owner_id   INTEGER NOT NULL REFERENCES owners(id),
  status     TEXT NOT NULL CHECK (status IN ('invited','active')),
  invited_at INTEGER NOT NULL,
  joined_at  INTEGER,
  PRIMARY KEY (group_id, owner_id)
);
CREATE INDEX IF NOT EXISTS group_members_owner ON group_members(owner_id);

CREATE TABLE IF NOT EXISTS group_shares (
  group_id INTEGER NOT NULL REFERENCES groups_(id) ON DELETE CASCADE,
  key_id   INTEGER NOT NULL REFERENCES keys(id),
  models   TEXT NOT NULL DEFAULT '*',
  PRIMARY KEY (group_id, key_id)
);
CREATE INDEX IF NOT EXISTS group_shares_key ON group_shares(key_id);
`

// Group membership statuses.
const (
	MemberInvited = "invited"
	MemberActive  = "active"
)

// MaxGroupMembers caps a group (family and friends, not a market).
const MaxGroupMembers = 20

// Group is a trusted group as one account sees it.
type Group struct {
	ID        int64         `json:"id"`
	Owner     int64         `json:"owner"`
	OwnerName string        `json:"ownerName"`
	Name      string        `json:"name"`
	CreatedAt time.Time     `json:"createdAt"`
	Members   []GroupMember `json:"members,omitempty"`
	Shares    []GroupShare  `json:"shares,omitempty"`
	MyStatus  string        `json:"myStatus,omitempty"` // for a member: invited | active; "" for the group's owner
}

// GroupMember is one invited or joined account.
type GroupMember struct {
	Owner    int64      `json:"owner"`
	Handle   string     `json:"handle"`
	Status   string     `json:"status"`
	JoinedAt *time.Time `json:"joinedAt,omitempty"`
}

// GroupShare is one device the group's owner shares, with the models it may run for members (globs).
type GroupShare struct {
	KeyID  int64    `json:"keyId"`
	Node   string   `json:"node"`
	Models []string `json:"models"`
}

// Group errors.
var (
	ErrNoGroup     = errors.New("no such group")
	ErrGroupFull   = errors.New("this group has the maximum number of members")
	ErrNotYourNode = errors.New("only your own devices can be shared")
)

// cleanGroupName trims and checks a group's name, which people choose freely (spaces, accents).
func cleanGroupName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 64 || strings.ContainsAny(name, "<>\"\x00") {
		return "", errors.New(`name: 1-64 bytes, without < > and "`)
	}
	return name, nil
}

// CreateGroup creates a group owned by owner.
func (s *Store) CreateGroup(owner int64, name string) (Group, error) {
	if _, err := s.UserByOwner(owner); err != nil {
		return Group{}, errors.New("groups belong to accounts")
	}
	var owned int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM groups_ WHERE owner_id=?`, owner).Scan(&owned); err != nil {
		return Group{}, err
	}
	if owned >= MaxGroupsPerAccount {
		return Group{}, errors.New("you have the maximum number of groups")
	}
	name, err := cleanGroupName(name)
	if err != nil {
		return Group{}, err
	}
	res, err := s.db.Exec(`INSERT INTO groups_(owner_id,name,created_at) VALUES(?,?,?)`, owner, name, time.Now().UnixMilli())
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return Group{}, errors.New("you already have a group with this name")
		}
		return Group{}, err
	}
	id, _ := res.LastInsertId()
	return s.GroupFor(owner, id)
}

// DeleteGroup deletes owner's group (members lose access at once).
func (s *Store) DeleteGroup(owner, id int64) error {
	res, err := s.db.Exec(`DELETE FROM groups_ WHERE id=? AND owner_id=?`, id, owner)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNoGroup
	}
	return nil
}

// ErrInviteNotSent is the one answer to every failed invite: it does not tell whether the account exists.
var ErrInviteNotSent = errors.New("could not invite that account (check the name; they may have too many open invitations)")

// Unanswered invitations an account can have: from one inviting account, and in total (invite spam without
// letting one account block everyone else's invitations). MaxGroupsPerAccount caps the groups one account owns.
const (
	MaxOpenInvitesFromOne = 2
	MaxOpenInvites        = 50
	MaxGroupsPerAccount   = 20
)

// InviteToGroup invites the account with handle to owner's group. The member cap and the invitee's open-invite cap
// are checked in the same transaction as the insert.
func (s *Store) InviteToGroup(owner, group int64, handle string) error {
	if !s.ownsGroup(owner, group) {
		return ErrNoGroup
	}
	h, err := NormalizeHandle(handle)
	if err != nil {
		return ErrInviteNotSent
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	var member int64
	if err := tx.QueryRow(`SELECT owner_id FROM users WHERE handle=? AND status='active'`, h).Scan(&member); err != nil || member == owner {
		return ErrInviteNotSent
	}
	var n, open int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM group_members WHERE group_id=?`, group).Scan(&n); err != nil {
		return err
	}
	if n >= MaxGroupMembers {
		return ErrGroupFull
	}
	// per inviter: one account cannot fill someone's invitations (griefing); in total: a bound for many inviters
	var fromOwner int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM group_members m JOIN groups_ g ON g.id=m.group_id
		WHERE m.owner_id=? AND m.status='invited' AND g.owner_id=?`, member, owner).Scan(&fromOwner); err != nil {
		return err
	}
	if err := tx.QueryRow(`SELECT COUNT(*) FROM group_members WHERE owner_id=? AND status='invited'`, member).Scan(&open); err != nil {
		return err
	}
	if fromOwner >= MaxOpenInvitesFromOne || open >= MaxOpenInvites {
		return ErrInviteNotSent
	}
	if _, err := tx.Exec(`INSERT INTO group_members(group_id,owner_id,status,invited_at) VALUES(?,?,?,?) ON CONFLICT DO NOTHING`,
		group, member, MemberInvited, time.Now().UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}

// RemoveFromGroup removes member from owner's group.
func (s *Store) RemoveFromGroup(owner, group, member int64) error {
	if !s.ownsGroup(owner, group) {
		return ErrNoGroup
	}
	_, err := s.leaveGroup(group, member)
	return err
}

// leaveGroup removes member from group and withdraws their provision opt-ins there, in one transaction; it
// reports whether a membership row went.
func (s *Store) leaveGroup(group, member int64) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback() //nolint:errcheck
	res, err := tx.Exec(`DELETE FROM group_members WHERE group_id=? AND owner_id=?`, group, member)
	if err != nil {
		return false, err
	}
	if err := withdrawMemberOptins(tx, group, member, time.Now()); err != nil { // provision.go
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, tx.Commit()
}

// AnswerGroupInvite accepts (join) or declines (leave) an invite; leave also works for an active member.
func (s *Store) AnswerGroupInvite(member, group int64, join bool) error {
	if !join {
		left, err := s.leaveGroup(group, member)
		if err == nil && !left {
			err = ErrNoGroup
		}
		return err
	}
	res, err := s.db.Exec(`UPDATE group_members SET status=?, joined_at=? WHERE group_id=? AND owner_id=? AND status=?`,
		MemberActive, time.Now().UnixMilli(), group, member, MemberInvited)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNoGroup
	}
	return nil
}

// ShareNode shares owner's active node key with the group, for models (globs; empty = all).
func (s *Store) ShareNode(owner, group, keyID int64, models []string) error {
	if !s.ownsGroup(owner, group) {
		return ErrNoGroup
	}
	var o int64
	var kind string
	if err := s.db.QueryRow(`SELECT owner_id, kind FROM keys WHERE id=? AND revoked_at IS NULL`, keyID).Scan(&o, &kind); err != nil || o != owner || kind != KindNode {
		return ErrNotYourNode
	}
	if st, err := s.ApprovalStatus(keyID); err != nil || st == ApprovalPending || st == ApprovalRejected {
		return errors.New("this device is not approved yet")
	}
	var clean []string
	for _, m := range models {
		m = strings.TrimSpace(m)
		if m == "" {
			continue
		}
		if _, err := path.Match(m, "x"); err != nil || len(m) > 64 {
			return errors.New("models: globs such as clip-* or mobilenet-v2-int8")
		}
		clean = append(clean, m)
	}
	if len(clean) == 0 {
		clean = []string{"*"}
	}
	_, err := s.db.Exec(`INSERT INTO group_shares(group_id,key_id,models) VALUES(?,?,?) ON CONFLICT(group_id,key_id) DO UPDATE SET models=excluded.models`,
		group, keyID, strings.Join(clean, ","))
	return err
}

// UnshareNode stops sharing a node with the group.
func (s *Store) UnshareNode(owner, group, keyID int64) error {
	if !s.ownsGroup(owner, group) {
		return ErrNoGroup
	}
	_, err := s.db.Exec(`DELETE FROM group_shares WHERE group_id=? AND key_id=?`, group, keyID)
	return err
}

func (s *Store) ownsGroup(owner, group int64) bool {
	var n int
	return s.db.QueryRow(`SELECT COUNT(*) FROM groups_ WHERE id=? AND owner_id=?`, group, owner).Scan(&n) == nil && n == 1
}

// GroupFor returns group id as viewer sees it: its owner sees members and shares; an invited or active member
// sees the group, its owner and (when active) the shared devices; anyone else gets ErrNoGroup.
func (s *Store) GroupFor(viewer, id int64) (Group, error) {
	var g Group
	var ts int64
	err := s.db.QueryRow(`SELECT g.id,g.owner_id,o.name,g.name,g.created_at FROM groups_ g JOIN owners o ON o.id=g.owner_id WHERE g.id=?`, id).
		Scan(&g.ID, &g.Owner, &g.OwnerName, &g.Name, &ts)
	if err != nil {
		return Group{}, ErrNoGroup
	}
	g.CreatedAt = time.UnixMilli(ts).UTC()
	if g.Owner != viewer {
		if err := s.db.QueryRow(`SELECT status FROM group_members WHERE group_id=? AND owner_id=?`, id, viewer).Scan(&g.MyStatus); err != nil {
			return Group{}, ErrNoGroup
		}
	}
	if g.Owner == viewer || g.MyStatus == MemberActive {
		rows, err := s.db.Query(`SELECT gs.key_id,k.name,gs.models FROM group_shares gs JOIN keys k ON k.id=gs.key_id
			WHERE gs.group_id=? AND k.revoked_at IS NULL ORDER BY k.name`, id)
		if err != nil {
			return Group{}, err
		}
		for rows.Next() {
			var sh GroupShare
			var models string
			if err := rows.Scan(&sh.KeyID, &sh.Node, &models); err != nil {
				rows.Close()
				return Group{}, err
			}
			sh.Models = strings.Split(models, ",")
			g.Shares = append(g.Shares, sh)
		}
		rows.Close()
	}
	if g.Owner == viewer {
		rows, err := s.db.Query(`SELECT m.owner_id,u.handle,m.status,m.joined_at FROM group_members m JOIN users u ON u.owner_id=m.owner_id
			WHERE m.group_id=? ORDER BY u.handle`, id)
		if err != nil {
			return Group{}, err
		}
		for rows.Next() {
			var m GroupMember
			var joined sql.NullInt64
			if err := rows.Scan(&m.Owner, &m.Handle, &m.Status, &joined); err != nil {
				rows.Close()
				return Group{}, err
			}
			if joined.Valid {
				t := time.UnixMilli(joined.Int64).UTC()
				m.JoinedAt = &t
			}
			g.Members = append(g.Members, m)
		}
		rows.Close()
	}
	return g, nil
}

// GroupsOf lists the groups viewer owns or was invited to / belongs to.
func (s *Store) GroupsOf(viewer int64) ([]Group, error) {
	rows, err := s.db.Query(`SELECT id FROM groups_ WHERE owner_id=? UNION SELECT group_id FROM group_members WHERE owner_id=? ORDER BY 1`, viewer, viewer)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	out := []Group{}
	for _, id := range ids {
		if g, err := s.GroupFor(viewer, id); err == nil {
			out = append(out, g)
		}
	}
	return out, nil
}

// SharedWith reports whether node key keyID may serve model for buyer: some group shares it with the model, and
// buyer is an active member of that group, and the node's owner and the buyer are both active accounts.
func (s *Store) SharedWith(buyer, keyID int64, model string) (bool, error) {
	rows, err := s.db.Query(`SELECT gs.models FROM group_shares gs
		JOIN groups_ g ON g.id=gs.group_id
		JOIN group_members m ON m.group_id=gs.group_id AND m.owner_id=? AND m.status='active'
		JOIN keys k ON k.id=gs.key_id AND k.owner_id=g.owner_id AND k.revoked_at IS NULL AND k.enabled=1
		JOIN users ou ON ou.owner_id=g.owner_id AND ou.status='active'
		JOIN users bu ON bu.owner_id=m.owner_id AND bu.status='active'
		WHERE gs.key_id=?`, buyer, keyID)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var models string
		if err := rows.Scan(&models); err != nil {
			return false, err
		}
		for _, m := range strings.Split(models, ",") {
			if m == "*" || m == model {
				return true, nil
			}
			if ok, _ := path.Match(m, model); ok {
				return true, nil
			}
		}
	}
	return false, rows.Err()
}

// SharesDeviceWith reports whether node key keyID is shared with account buyer in any of the buyer's active
// groups, for any model: the buyer's group pages then name the device, so answers to the buyer may too.
func (s *Store) SharesDeviceWith(buyer, keyID int64) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM group_shares gs
		JOIN groups_ g ON g.id=gs.group_id
		JOIN group_members m ON m.group_id=gs.group_id AND m.owner_id=? AND m.status='active'
		JOIN keys k ON k.id=gs.key_id AND k.owner_id=g.owner_id AND k.revoked_at IS NULL AND k.enabled=1
		JOIN users ou ON ou.owner_id=g.owner_id AND ou.status='active'
		JOIN users bu ON bu.owner_id=m.owner_id AND bu.status='active'
		WHERE gs.key_id=?`, buyer, keyID).Scan(&n)
	return n > 0, err
}
