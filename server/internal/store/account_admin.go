// SPDX-License-Identifier: Apache-2.0

package store

import (
	"errors"
	"fmt"
	"strconv"
	"time"
)

// The operator's view of accounts (docs/ACCOUNTS.md, "Operator controls"): the account cap, a paged account list
// and deleting an account.

const metaMaxAccounts = "accounts.maxAccounts"

// MaxAccountsLimit is the highest account cap the operator can set.
const MaxAccountsLimit = 100000

// MaxAccounts returns the stored account cap, or def when the operator never set one.
func (s *Store) MaxAccounts(def int) int {
	if n, err := strconv.Atoi(s.meta(metaMaxAccounts)); err == nil && n >= 1 && n <= MaxAccountsLimit {
		return n
	}
	return def
}

// SetAccountPolicy stores the registration policy and the account cap together; an empty policy or a zero cap
// leaves that one as it is.
func (s *Store) SetAccountPolicy(registration string, maxAccounts int) error {
	if registration != "" && !ValidRegistration(registration) {
		return fmt.Errorf("registration: one of invite, open, closed")
	}
	if maxAccounts != 0 && (maxAccounts < 1 || maxAccounts > MaxAccountsLimit) {
		return fmt.Errorf("maxAccounts: 1..%d", MaxAccountsLimit)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if registration != "" {
		if err := s.setMeta(tx, metaRegistration, registration); err != nil {
			return err
		}
	}
	if maxAccounts != 0 {
		if err := s.setMeta(tx, metaMaxAccounts, strconv.Itoa(maxAccounts)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// AccountSummary is one row of the operator's account list.
type AccountSummary struct {
	User
	LastSeen *time.Time `json:"lastSeen,omitempty"` // latest session activity, passkey use or key use
	Keys     int        `json:"keys"`               // active client keys
	Nodes    int        `json:"nodes"`              // active node keys (paired devices)
	Limits   Limits     `json:"limits"`
}

// AccountCount is the number of accounts.
func (s *Store) AccountCount() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n)
	return n, err
}

// AccountsPage lists accounts by id, limit at a time from offset, and the total count.
func (s *Store) AccountsPage(limit, offset int) ([]AccountSummary, int, error) {
	total, err := s.AccountCount()
	if err != nil {
		return nil, 0, err
	}
	rows, err := s.db.Query(`SELECT u.id,u.owner_id,u.handle,u.display_name,u.webauthn_id,u.status,u.created_at,
		(SELECT COUNT(*) FROM passkeys p WHERE p.user_id=u.id),
		MAX(COALESCE((SELECT MAX(last_seen) FROM account_sessions WHERE user_id=u.id),0),
		    COALESCE((SELECT MAX(last_used_at) FROM passkeys WHERE user_id=u.id),0),
		    COALESCE((SELECT MAX(last_used_at) FROM keys WHERE owner_id=u.owner_id),0)),
		(SELECT COUNT(*) FROM keys WHERE owner_id=u.owner_id AND kind='client' AND revoked_at IS NULL),
		(SELECT COUNT(*) FROM keys WHERE owner_id=u.owner_id AND kind='node' AND revoked_at IS NULL),
		COALESCE(l.max_keys,0),COALESCE(l.max_nodes,0),COALESCE(l.rate_per_min,0),COALESCE(l.daily_quota,0),
		COALESCE(l.monthly_bytes,0),COALESCE(l.max_in_flight,0)
		FROM users u LEFT JOIN account_limits l ON l.owner_id=u.owner_id ORDER BY u.id LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []AccountSummary{}
	for rows.Next() {
		var a AccountSummary
		var created, seen int64
		l := &a.Limits
		if err := rows.Scan(&a.ID, &a.Owner, &a.Handle, &a.DisplayName, &a.WebAuthnID, &a.Status, &created, &a.Passkeys,
			&seen, &a.Keys, &a.Nodes, &l.MaxKeys, &l.MaxNodes, &l.RatePerMin, &l.DailyQuota, &l.MonthlyBytes, &l.MaxInFlight); err != nil {
			return nil, 0, err
		}
		a.CreatedAt = time.UnixMilli(created).UTC()
		if seen > 0 {
			t := time.UnixMilli(seen).UTC()
			a.LastSeen = &t
		}
		out = append(out, a)
	}
	return out, total, rows.Err()
}

// ErrConfirmHandle refuses a delete whose confirmation is not the account's handle.
var ErrConfirmHandle = errors.New("confirm: type the account's name exactly to delete it")

// DeleteAccount removes account uid in one transaction. confirm must equal its handle. Its keys are revoked (the
// rows stay, so the request audit and usage keep their names), its devices are unpaired (pending approvals,
// device requests and device probes go), and its passkeys, recovery codes, sessions, limits, teams, key limits,
// budget alerts, groups, group memberships and shares, provision requests and opt-ins, listings, its reports of uses with their events, and the user row are deleted. The owner row stays,
// so the handle is never handed to someone else and every key and ledger row still names a valid owner. An
// "account-deleted" event records who did it. It returns the deleted user and the ids of the keys it revoked.
func (s *Store) DeleteAccount(uid int64, confirm, actor, ip string) (User, []int64, error) {
	u, err := s.User(uid)
	if err != nil {
		return User{}, nil, err
	}
	if confirm != u.Handle {
		return User{}, nil, ErrConfirmHandle
	}
	tx, err := s.db.Begin()
	if err != nil {
		return User{}, nil, err
	}
	defer tx.Rollback() //nolint:errcheck
	var still int       // a concurrent delete went first: nothing left to do, and no second event
	if err := tx.QueryRow(`SELECT COUNT(*) FROM users WHERE id=? AND handle=?`, uid, u.Handle).Scan(&still); err != nil {
		return User{}, nil, err
	}
	if still == 0 {
		return User{}, nil, ErrNoUser
	}
	owner := u.Owner
	var revoked []int64
	rows, err := tx.Query(`SELECT id FROM keys WHERE owner_id=? AND revoked_at IS NULL`, owner)
	if err != nil {
		return User{}, nil, err
	}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return User{}, nil, err
		}
		revoked = append(revoked, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return User{}, nil, err
	}
	now := time.Now().UnixMilli()
	const ownerKeys = `(SELECT id FROM keys WHERE owner_id=?)`
	const ownerGroups = `(SELECT id FROM groups_ WHERE owner_id=?)`
	const ownerTeams = `(SELECT id FROM teams WHERE owner_id=?)`
	steps := []struct {
		q    string
		args []any
	}{
		{`UPDATE keys SET enabled=0, revoked_at=? WHERE owner_id=? AND revoked_at IS NULL`, []any{now, owner}},
		{`DELETE FROM node_probes WHERE key_id IN ` + ownerKeys, []any{owner}},
		{`DELETE FROM node_approvals WHERE key_id IN ` + ownerKeys, []any{owner}},
		{`DELETE FROM device_auth WHERE owner_id=? OR key_id IN ` + ownerKeys, []any{owner, owner}},
		{`DELETE FROM alerts_fired WHERE (scope='key' AND scope_id IN ` + ownerKeys + `) OR (scope='team' AND scope_id IN ` + ownerTeams + `)`, []any{owner, owner}},
		{`DELETE FROM key_limits WHERE key_id IN ` + ownerKeys + ` OR team_id IN ` + ownerTeams, []any{owner, owner}},
		{`DELETE FROM teams WHERE owner_id=?`, []any{owner}},
		{`DELETE FROM alert_configs WHERE owner_id=?`, []any{owner}},
		{`DELETE FROM provision_optins WHERE owner_id=? OR node_key_id IN ` + ownerKeys, []any{owner, owner}},
		{`DELETE FROM provision_requests WHERE requester_id=? OR group_id IN ` + ownerGroups, []any{owner, owner}},
		{`DELETE FROM group_shares WHERE key_id IN ` + ownerKeys + ` OR group_id IN ` + ownerGroups, []any{owner, owner}},
		{`DELETE FROM group_members WHERE owner_id=? OR group_id IN ` + ownerGroups, []any{owner, owner}},
		{`DELETE FROM groups_ WHERE owner_id=?`, []any{owner}},
		{`DELETE FROM listings WHERE owner_id=?`, []any{owner}},
		{`DELETE FROM account_limits WHERE owner_id=?`, []any{owner}},
		{`DELETE FROM node_device_keys WHERE key_id IN ` + ownerKeys, []any{owner}},
		{`DELETE FROM imported_nodes WHERE owner_id=?`, []any{owner}},
		{`DELETE FROM account_enrolments WHERE user_id=?`, []any{uid}},
		{`DELETE FROM passkeys WHERE user_id=?`, []any{uid}},
		{`DELETE FROM recovery_codes WHERE user_id=?`, []any{uid}},
		{`DELETE FROM account_sessions WHERE user_id=?`, []any{uid}},
		{`DELETE FROM users WHERE id=?`, []any{uid}},
		{`DELETE FROM meta WHERE k=?`, []any{fmt.Sprintf("accounts.disabledKeys.%d", owner)}},
		{`INSERT INTO account_events(ts,owner_id,actor,event,ip,detail) VALUES(?,?,?,?,?,?)`,
			[]any{now, owner, actor, "account-deleted", ip, u.Handle + ": " + strconv.Itoa(len(revoked)) + " key(s) revoked"}},
	}
	if err := deleteReports(tx, `owner_id=?`, owner); err != nil {
		return User{}, nil, fmt.Errorf("delete account: %w", err)
	}
	for _, st := range steps {
		if _, err := tx.Exec(st.q, st.args...); err != nil {
			return User{}, nil, fmt.Errorf("delete account: %w", err)
		}
	}
	err = tx.Commit()
	s.listCache.drop() // the account's listings are gone
	if err != nil {
		return User{}, nil, err
	}
	return u, revoked, nil
}
