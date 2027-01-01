// SPDX-License-Identifier: Apache-2.0

package store

import (
	"path"
	"strings"
)

// Shares is what trusted groups share with one account: a node's key id and the model patterns of each share.
type Shares map[int64][]string

// SharesFor reads the shares of account buyer in one query: what SharesDeviceWith answers for one device, for every
// device. A share counts while buyer is an active member of the group, and the node's owner and buyer are both active
// accounts.
func (s *Store) SharesFor(buyer int64) (Shares, error) {
	rows, err := s.db.Query(`SELECT gs.key_id, gs.models FROM group_members m
		JOIN groups_ g ON g.id=m.group_id
		JOIN group_shares gs ON gs.group_id=m.group_id
		JOIN keys k ON k.id=gs.key_id AND k.owner_id=g.owner_id AND k.revoked_at IS NULL AND k.enabled=1
		JOIN users ou ON ou.owner_id=g.owner_id AND ou.status='active'
		JOIN users bu ON bu.owner_id=m.owner_id AND bu.status='active'
		WHERE m.owner_id=? AND m.status='active'`, buyer)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := Shares{}
	for rows.Next() {
		var key int64
		var models string
		if err := rows.Scan(&key, &models); err != nil {
			return nil, err
		}
		out[key] = append(out[key], models)
	}
	return out, rows.Err()
}

// Device reports whether the node is shared at all: the account then knows it by its name.
func (s Shares) Device(keyID int64) bool { return len(s[keyID]) > 0 }

// Model reports whether the node is shared for model.
func (s Shares) Model(keyID int64, model string) bool {
	for _, models := range s[keyID] {
		for _, m := range strings.Split(models, ",") {
			if m == "*" || m == model {
				return true
			}
			if ok, _ := path.Match(m, model); ok {
				return true
			}
		}
	}
	return false
}
