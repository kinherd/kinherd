// SPDX-License-Identifier: Apache-2.0

package store

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Self-service accounts (docs/ACCOUNTS.md): a user is a passkey sign-in identity for one owner. The tables hold
// passkeys as opaque bytes (the WebAuthn credential, serialized by the server package), recovery codes, sessions and
// invites only as hashes, the operator's registration policy and per-account limits, and the account events log.
const accountSchema = `
CREATE TABLE IF NOT EXISTS users (
  id           INTEGER PRIMARY KEY,
  owner_id     INTEGER NOT NULL UNIQUE REFERENCES owners(id),
  handle       TEXT NOT NULL UNIQUE,
  display_name TEXT NOT NULL DEFAULT '',
  webauthn_id  BLOB NOT NULL UNIQUE,
  status       TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active','disabled')),
  created_at   INTEGER NOT NULL,
  invite_id    INTEGER
);

CREATE TABLE IF NOT EXISTS passkeys (
  id            INTEGER PRIMARY KEY,
  user_id       INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  credential_id BLOB NOT NULL UNIQUE,
  data          BLOB NOT NULL,
  name          TEXT NOT NULL DEFAULT '',
  created_at    INTEGER NOT NULL,
  last_used_at  INTEGER
);
CREATE INDEX IF NOT EXISTS passkeys_user ON passkeys(user_id);

CREATE TABLE IF NOT EXISTS recovery_codes (
  id      INTEGER PRIMARY KEY,
  user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  hash    TEXT NOT NULL UNIQUE,
  used_at INTEGER
);

CREATE TABLE IF NOT EXISTS account_sessions (
  hash       TEXT PRIMARY KEY,
  user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  csrf       TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  last_seen  INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  ip         TEXT NOT NULL DEFAULT '',
  user_agent TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS account_sessions_user ON account_sessions(user_id);

CREATE TABLE IF NOT EXISTS invites (
  id         INTEGER PRIMARY KEY,
  hash       TEXT NOT NULL UNIQUE,
  note       TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  uses_left  INTEGER NOT NULL CHECK (uses_left >= 0),
  revoked_at INTEGER,
  handle     TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS account_limits (
  owner_id     INTEGER PRIMARY KEY REFERENCES owners(id),
  max_keys     INTEGER NOT NULL,
  max_nodes    INTEGER NOT NULL,
  rate_per_min INTEGER NOT NULL,
  daily_quota  INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS account_events (
  id       INTEGER PRIMARY KEY,
  ts       INTEGER NOT NULL,
  owner_id INTEGER,
  actor    TEXT NOT NULL CHECK (actor IN ('account','admin','system')),
  event    TEXT NOT NULL,
  ip       TEXT NOT NULL DEFAULT '',
  detail   TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS account_events_owner ON account_events(owner_id, ts);
`

// Registration policies.
const (
	RegistrationInvite = "invite" // default: an invite from the operator is needed
	RegistrationOpen   = "open"
	RegistrationClosed = "closed"
)

// ValidRegistration reports whether p is a registration policy.
func ValidRegistration(p string) bool {
	return p == RegistrationInvite || p == RegistrationOpen || p == RegistrationClosed
}

const metaRegistration = "accounts.registration"

// User statuses.
const (
	UserActive   = "active"
	UserDisabled = "disabled"
)

// User is a self-service account.
type User struct {
	ID          int64     `json:"id"`
	Owner       int64     `json:"owner"`
	Handle      string    `json:"handle"`
	DisplayName string    `json:"displayName"`
	WebAuthnID  []byte    `json:"-"`
	Status      string    `json:"status"`
	InviteID    int64     `json:"-"` // the invite that admitted the account (set by CreateAccount only; 0 = none)
	CreatedAt   time.Time `json:"createdAt"`
	Passkeys    int       `json:"passkeys"`
}

// Limits caps what one account may create and use. RatePerMin and DailyQuota cap all its client keys together, and each
// one that has no value of its own.
type Limits struct {
	MaxKeys    int `json:"maxKeys"`
	MaxNodes   int `json:"maxNodes"`
	RatePerMin int `json:"ratePerMin"`
	DailyQuota int `json:"dailyQuota"`
	// MonthlyBytes caps the request and response bytes the hub relays for the account's client keys in a UTC
	// calendar month; MaxInFlight caps its requests running at once. 0 = no cap.
	MonthlyBytes int64 `json:"monthlyBytes"`
	MaxInFlight  int   `json:"maxInFlight"`
}

// Passkey is one stored WebAuthn credential; Data is the serialized credential (owned by the server package).
type Passkey struct {
	ID           int64      `json:"id"`
	UserID       int64      `json:"-"`
	CredentialID []byte     `json:"-"`
	Data         []byte     `json:"-"`
	Name         string     `json:"name"`
	CreatedAt    time.Time  `json:"createdAt"`
	LastUsedAt   *time.Time `json:"lastUsedAt,omitempty"`
}

// Account errors.
var (
	ErrHandleTaken     = errors.New("this name is taken")
	ErrBadHandle       = errors.New("name: 3-32 characters from a-z 0-9 _ - starting with a letter or digit")
	ErrNoUser          = errors.New("no such account")
	ErrInviteInvalid   = errors.New("this invite is not valid (used, revoked or expired)")
	ErrLastPasskey     = errors.New("this is the account's last passkey and no recovery codes are left")
	ErrRecoveryInvalid = errors.New("this recovery code is not valid")
	ErrNoInvite        = errors.New("no such invite, or already revoked")
	ErrInviteHandle    = errors.New("this invite is for another name")
	ErrAccountDisabled = errors.New("this account is disabled")
)

// Handles never contain ".": an account's keys and nodes are named "<handle>.<name>", so no account can create a
// name inside another's namespace.
var handleRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{2,31}$`)

// reservedHandles are names an account may not take.
var reservedHandles = map[string]bool{"admin": true, "administrator": true, "home": true, "operator": true, "root": true,
	"support": true, "system": true, "hub": true, "account": true, "accounts": true, "security": true, "help": true}

// NormalizeHandle lowercases and trims a handle and checks its form.
func NormalizeHandle(h string) (string, error) {
	h = strings.ToLower(strings.TrimSpace(h))
	if !handleRE.MatchString(h) {
		return "", ErrBadHandle
	}
	return h, nil
}

// HandleOf returns the account handle a key or node name is namespaced under ("" when none is).
func (s *Store) HandleOf(name string) string {
	i := strings.IndexByte(name, '.')
	if i <= 0 {
		return ""
	}
	var h string
	if s.db.QueryRow(`SELECT handle FROM users WHERE handle=?`, strings.ToLower(name[:i])).Scan(&h) != nil {
		return ""
	}
	return h
}

// RecoveryCodes is the number of codes an account gets.
const RecoveryCodes = 10

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// newRecoveryCode is 16 base32 characters (80 bits) shown as XXXX-XXXX-XXXX-XXXX.
func newRecoveryCode() string {
	b := make([]byte, 10)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	s := b32.EncodeToString(b)
	return s[0:4] + "-" + s[4:8] + "-" + s[8:12] + "-" + s[12:16]
}

// canonicalCode drops separators and spaces and uppercases, so "abcd efgh-…" matches.
func canonicalCode(c string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(c) {
		if (r >= 'A' && r <= 'Z') || (r >= '2' && r <= '7') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// TokenHash is the at-rest form of a session token or invite code (high-entropy random values, so plain SHA-256).
func TokenHash(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}

// RandomToken returns n random bytes in hex.
func RandomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// RegistrationPolicy returns the stored policy, or def when the operator never set one.
func (s *Store) RegistrationPolicy(def string) string {
	if p := s.meta(metaRegistration); ValidRegistration(p) {
		return p
	}
	if ValidRegistration(def) {
		return def
	}
	return RegistrationInvite
}

// SetRegistrationPolicy stores the operator's policy.
func (s *Store) SetRegistrationPolicy(p string) error {
	if !ValidRegistration(p) {
		return fmt.Errorf("registration: one of invite, open, closed")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if err := s.setMeta(tx, metaRegistration, p); err != nil {
		return err
	}
	return tx.Commit()
}

// NewAccount is a registration: the handle, the first passkey and the invite that admitted it (0 = none).
type NewAccount struct {
	Handle      string
	DisplayName string
	WebAuthnID  []byte
	Passkey     Passkey // CredentialID, Data, Name
	InviteCode  string  // required unless the policy is open
	Limits      Limits
	MaxAccounts int // 0 = no cap
}

// ErrTooManyAccounts is returned when the hub's account cap is reached.
var ErrTooManyAccounts = errors.New("this hub accepts no more accounts")

// CreateAccount creates the owner (and wallet), the user, its first passkey, its limits and its recovery codes in
// one transaction, consuming one use of the invite when a code is given. It returns the user and the recovery codes
// in clear (shown once).
func (s *Store) CreateAccount(na NewAccount) (User, []string, error) {
	h, err := NormalizeHandle(na.Handle)
	if err != nil {
		return User{}, nil, err
	}
	if reservedHandles[h] {
		return User{}, nil, ErrHandleTaken
	}
	if len(na.WebAuthnID) == 0 || len(na.Passkey.CredentialID) == 0 || len(na.Passkey.Data) == 0 {
		return User{}, nil, errors.New("a passkey is required")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return User{}, nil, err
	}
	defer tx.Rollback() //nolint:errcheck
	now := time.Now().UnixMilli()
	if na.MaxAccounts > 0 {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n); err != nil {
			return User{}, nil, err
		}
		if n >= na.MaxAccounts {
			return User{}, nil, ErrTooManyAccounts
		}
	}
	var invite sql.NullInt64
	if na.InviteCode != "" {
		var id int64
		var pinned string
		err := tx.QueryRow(`SELECT id,handle FROM invites WHERE hash=? AND revoked_at IS NULL AND expires_at>? AND uses_left>0`,
			TokenHash(na.InviteCode), now).Scan(&id, &pinned)
		if err != nil {
			return User{}, nil, ErrInviteInvalid
		}
		if pinned != "" && pinned != h {
			return User{}, nil, ErrInviteHandle
		}
		if _, err := tx.Exec(`UPDATE invites SET uses_left=uses_left-1 WHERE id=?`, id); err != nil {
			return User{}, nil, err
		}
		invite = sql.NullInt64{Int64: id, Valid: true}
	}
	res, err := tx.Exec(`INSERT INTO owners(name,created_at) VALUES(?,?)`, h, now)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return User{}, nil, ErrHandleTaken
		}
		return User{}, nil, err
	}
	owner, _ := res.LastInsertId()
	res, err = tx.Exec(`INSERT INTO users(owner_id,handle,display_name,webauthn_id,status,created_at,invite_id) VALUES(?,?,?,?,?,?,?)`,
		owner, h, strings.TrimSpace(na.DisplayName), na.WebAuthnID, UserActive, now, invite)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return User{}, nil, ErrHandleTaken
		}
		return User{}, nil, err
	}
	uid, _ := res.LastInsertId()
	if _, err := tx.Exec(`INSERT INTO passkeys(user_id,credential_id,data,name,created_at) VALUES(?,?,?,?,?)`,
		uid, na.Passkey.CredentialID, na.Passkey.Data, passkeyName(na.Passkey.Name), now); err != nil {
		return User{}, nil, err
	}
	l := na.Limits
	if err := insertLimits(tx, owner, l); err != nil {
		return User{}, nil, err
	}
	codes, err := replaceRecoveryCodes(tx, uid)
	if err != nil {
		return User{}, nil, err
	}
	if err := tx.Commit(); err != nil {
		return User{}, nil, err
	}
	u, err := s.User(uid)
	u.InviteID = invite.Int64
	return u, codes, err
}

func passkeyName(n string) string {
	n = strings.TrimSpace(n)
	if n == "" {
		return "Passkey"
	}
	if len(n) > 64 {
		n = n[:64]
	}
	return n
}

func replaceRecoveryCodes(tx *sql.Tx, uid int64) ([]string, error) {
	if _, err := tx.Exec(`DELETE FROM recovery_codes WHERE user_id=?`, uid); err != nil {
		return nil, err
	}
	codes := make([]string, RecoveryCodes)
	for i := range codes {
		codes[i] = newRecoveryCode()
		if _, err := tx.Exec(`INSERT INTO recovery_codes(user_id,hash) VALUES(?,?)`, uid, TokenHash(canonicalCode(codes[i]))); err != nil {
			return nil, err
		}
	}
	return codes, nil
}

// RegenerateRecoveryCodes replaces all of the user's codes with ten new ones.
func (s *Store) RegenerateRecoveryCodes(uid int64) ([]string, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck
	codes, err := replaceRecoveryCodes(tx, uid)
	if err != nil {
		return nil, err
	}
	return codes, tx.Commit()
}

// RecoveryCodesLeft counts the user's unused codes.
func (s *Store) RecoveryCodesLeft(uid int64) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM recovery_codes WHERE user_id=? AND used_at IS NULL`, uid).Scan(&n)
	return n, err
}

// UseRecoveryCode signs in with a recovery code: the code must be unused and belong to the active account handle;
// it is marked used. The user is returned.
func (s *Store) UseRecoveryCode(handle, code string) (User, error) {
	h, err := NormalizeHandle(handle)
	if err != nil {
		return User{}, ErrRecoveryInvalid
	}
	tx, err := s.db.Begin()
	if err != nil {
		return User{}, err
	}
	defer tx.Rollback() //nolint:errcheck
	var uid int64
	err = tx.QueryRow(`SELECT u.id FROM recovery_codes r JOIN users u ON u.id=r.user_id
		WHERE u.handle=? AND u.status='active' AND r.hash=? AND r.used_at IS NULL`, h, TokenHash(canonicalCode(code))).Scan(&uid)
	if err != nil {
		return User{}, ErrRecoveryInvalid
	}
	if _, err := tx.Exec(`UPDATE recovery_codes SET used_at=? WHERE user_id=? AND hash=?`, time.Now().UnixMilli(), uid,
		TokenHash(canonicalCode(code))); err != nil {
		return User{}, err
	}
	if err := tx.Commit(); err != nil {
		return User{}, err
	}
	return s.User(uid)
}

const userSelect = `SELECT u.id,u.owner_id,u.handle,u.display_name,u.webauthn_id,u.status,u.created_at,
	(SELECT COUNT(*) FROM passkeys p WHERE p.user_id=u.id) FROM users u`

func scanUser(row interface{ Scan(...any) error }) (User, error) {
	var u User
	var ts int64
	if err := row.Scan(&u.ID, &u.Owner, &u.Handle, &u.DisplayName, &u.WebAuthnID, &u.Status, &ts, &u.Passkeys); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return User{}, ErrNoUser
		}
		return User{}, err
	}
	u.CreatedAt = time.UnixMilli(ts).UTC()
	return u, nil
}

// User returns the user with id.
func (s *Store) User(id int64) (User, error) {
	return scanUser(s.db.QueryRow(userSelect+` WHERE u.id=?`, id))
}

// UserByWebAuthnID returns the user whose WebAuthn user handle is wid (discoverable sign-in).
func (s *Store) UserByWebAuthnID(wid []byte) (User, error) {
	return scanUser(s.db.QueryRow(userSelect+` WHERE u.webauthn_id=?`, wid))
}

// UserByOwner returns the account of owner (ErrNoUser for the operator and other owners without one).
func (s *Store) UserByOwner(owner int64) (User, error) {
	return scanUser(s.db.QueryRow(userSelect+` WHERE u.owner_id=?`, owner))
}

// Users lists all accounts, oldest first.
func (s *Store) Users() ([]User, error) {
	rows, err := s.db.Query(userSelect + ` ORDER BY u.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []User{}
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// SetUserStatus enables or disables an account; disabling deletes its sessions.
func (s *Store) SetUserStatus(uid int64, status string) error {
	if status != UserActive && status != UserDisabled {
		return fmt.Errorf("status: active or disabled")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	res, err := tx.Exec(`UPDATE users SET status=? WHERE id=?`, status, uid)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNoUser
	}
	if status == UserDisabled {
		if _, err := tx.Exec(`DELETE FROM account_sessions WHERE user_id=?`, uid); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// accountActive returns ErrAccountDisabled unless owner is an account that is on. A transaction that makes a key for an
// account asks it: disabling writes the status first and turns off the keys it then finds, so one of the two sees the other.
func accountActive(q queryRower, owner int64) error {
	var status string
	err := q.QueryRow(`SELECT status FROM users WHERE owner_id=?`, owner).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) || err == nil && status != UserActive {
		return ErrAccountDisabled
	}
	return err
}

// Passkeys lists the user's passkeys, oldest first.
func (s *Store) Passkeys(uid int64) ([]Passkey, error) {
	rows, err := s.db.Query(`SELECT id,user_id,credential_id,data,name,created_at,last_used_at FROM passkeys WHERE user_id=? ORDER BY id`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Passkey{}
	for rows.Next() {
		var p Passkey
		var ts int64
		var used sql.NullInt64
		if err := rows.Scan(&p.ID, &p.UserID, &p.CredentialID, &p.Data, &p.Name, &ts, &used); err != nil {
			return nil, err
		}
		p.CreatedAt = time.UnixMilli(ts).UTC()
		if used.Valid {
			t := time.UnixMilli(used.Int64).UTC()
			p.LastUsedAt = &t
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// AddPasskey stores another credential for the user.
func (s *Store) AddPasskey(uid int64, p Passkey) error {
	if len(p.CredentialID) == 0 || len(p.Data) == 0 {
		return errors.New("a passkey is required")
	}
	_, err := s.db.Exec(`INSERT INTO passkeys(user_id,credential_id,data,name,created_at) VALUES(?,?,?,?,?)`,
		uid, p.CredentialID, p.Data, passkeyName(p.Name), time.Now().UnixMilli())
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return errors.New("this passkey is already registered")
	}
	return err
}

// PasskeyUsed stores the credential's updated data (sign counter, flags) after a sign-in.
func (s *Store) PasskeyUsed(uid int64, credentialID, data []byte) error {
	_, err := s.db.Exec(`UPDATE passkeys SET data=?, last_used_at=? WHERE user_id=? AND credential_id=?`, data, time.Now().UnixMilli(), uid, credentialID)
	return err
}

// RemovePasskey deletes one of the user's passkeys; the last one is kept unless unused recovery codes remain.
func (s *Store) RemovePasskey(uid, id int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	var n, codes int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM passkeys WHERE user_id=?`, uid).Scan(&n); err != nil {
		return err
	}
	if err := tx.QueryRow(`SELECT COUNT(*) FROM recovery_codes WHERE user_id=? AND used_at IS NULL`, uid).Scan(&codes); err != nil {
		return err
	}
	if n <= 1 && codes == 0 {
		return ErrLastPasskey
	}
	res, err := tx.Exec(`DELETE FROM passkeys WHERE id=? AND user_id=?`, id, uid)
	if err != nil {
		return err
	}
	if k, _ := res.RowsAffected(); k == 0 {
		return errors.New("no such passkey")
	}
	return tx.Commit()
}

// AccountSession is a signed-in browser.
type AccountSession struct {
	Hash      string    `json:"-"`
	UserID    int64     `json:"-"`
	CSRF      string    `json:"-"`
	CreatedAt time.Time `json:"createdAt"`
	LastSeen  time.Time `json:"lastSeen"`
	ExpiresAt time.Time `json:"expiresAt"`
	IP        string    `json:"ip"`
	UserAgent string    `json:"userAgent"`
	ReauthAt  time.Time `json:"-"` // last proof of the person: sign-in, recovery code or a passkey confirmation
}

// CreateSession stores a new session for uid and returns its token (in clear, for the cookie) and CSRF token.
func (s *Store) CreateSession(uid int64, ip, ua string, absolute time.Duration) (token, csrf string, err error) {
	token, csrf = RandomToken(32), RandomToken(32)
	now := time.Now()
	if len(ua) > 200 {
		ua = ua[:200]
	}
	_, err = s.db.Exec(`INSERT INTO account_sessions(hash,user_id,csrf,created_at,last_seen,expires_at,ip,user_agent,reauth_at) VALUES(?,?,?,?,?,?,?,?,?)`,
		TokenHash(token), uid, csrf, now.UnixMilli(), now.UnixMilli(), now.Add(absolute).UnixMilli(), ip, ua, now.UnixMilli())
	return token, csrf, err
}

// Session returns the live session for token and its active user, refreshing last_seen. A session idle longer than
// idle, past its absolute expiry, or whose account is gone or disabled is deleted and reported as absent.
func (s *Store) Session(token string, idle time.Duration) (AccountSession, User, bool) {
	if len(token) != 64 {
		return AccountSession{}, User{}, false
	}
	h := TokenHash(token)
	var a AccountSession
	var c, seen, exp, re int64
	err := s.db.QueryRow(`SELECT hash,user_id,csrf,created_at,last_seen,expires_at,ip,user_agent,reauth_at FROM account_sessions WHERE hash=?`, h).
		Scan(&a.Hash, &a.UserID, &a.CSRF, &c, &seen, &exp, &a.IP, &a.UserAgent, &re)
	a.ReauthAt = time.UnixMilli(re)
	if err != nil {
		return AccountSession{}, User{}, false
	}
	now := time.Now()
	if now.UnixMilli() > exp || now.Sub(time.UnixMilli(seen)) > idle {
		_, _ = s.db.Exec(`DELETE FROM account_sessions WHERE hash=?`, h)
		return AccountSession{}, User{}, false
	}
	u, err := s.User(a.UserID)
	if err != nil && !errors.Is(err, ErrNoUser) { // not read: the session stays, only this request goes without it
		return AccountSession{}, User{}, false
	}
	if err != nil || u.Status != UserActive {
		_, _ = s.db.Exec(`DELETE FROM account_sessions WHERE hash=?`, h)
		return AccountSession{}, User{}, false
	}
	if now.Sub(time.UnixMilli(seen)) > time.Minute { // keep writes rare
		_, _ = s.db.Exec(`UPDATE account_sessions SET last_seen=? WHERE hash=?`, now.UnixMilli(), h)
	}
	a.CreatedAt, a.LastSeen, a.ExpiresAt = time.UnixMilli(c).UTC(), time.UnixMilli(seen).UTC(), time.UnixMilli(exp).UTC()
	return a, u, true
}

// MarkReauth records that the session just proved the person again (a passkey confirmation).
func (s *Store) MarkReauth(token string) error {
	_, err := s.db.Exec(`UPDATE account_sessions SET reauth_at=? WHERE hash=?`, time.Now().UnixMilli(), TokenHash(token))
	return err
}

// Sessions lists the user's sessions that still work (idle is how long one lasts unused), newest first. Ended ones stay in
// the database until PruneSignins.
func (s *Store) Sessions(uid int64, idle time.Duration) ([]AccountSession, error) {
	now := time.Now()
	rows, err := s.db.Query(`SELECT hash,user_id,csrf,created_at,last_seen,expires_at,ip,user_agent FROM account_sessions WHERE user_id=? AND expires_at>=? AND last_seen>=? ORDER BY last_seen DESC`,
		uid, now.UnixMilli(), now.Add(-idle).UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AccountSession{}
	for rows.Next() {
		var a AccountSession
		var c, seen, exp int64
		if err := rows.Scan(&a.Hash, &a.UserID, &a.CSRF, &c, &seen, &exp, &a.IP, &a.UserAgent); err != nil {
			return nil, err
		}
		a.CreatedAt, a.LastSeen, a.ExpiresAt = time.UnixMilli(c).UTC(), time.UnixMilli(seen).UTC(), time.UnixMilli(exp).UTC()
		out = append(out, a)
	}
	return out, rows.Err()
}

// DeleteSession signs one session out (by its token).
func (s *Store) DeleteSession(token string) error {
	_, err := s.db.Exec(`DELETE FROM account_sessions WHERE hash=?`, TokenHash(token))
	return err
}

// DeleteSessions signs out every session of uid except the one whose token is keep ("" = all).
func (s *Store) DeleteSessions(uid int64, keep string) (int, error) {
	res, err := s.db.Exec(`DELETE FROM account_sessions WHERE user_id=? AND hash<>?`, uid, TokenHash(keep))
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// signinStep is pruneStep for the tables of PruneSignins: they have no index on the time, and one or two on random
// hashes.
const signinStep = 1000

// PruneSignins deletes what sign-in and pairing leave behind, days after it stopped working: sessions (idle is how long
// one lasts unused), pairing codes, device requests, account enrolment codes and used recovery codes. Invites stay, and so
// do the newest pairing code and device request: SQLite would give their number, which people and tools ask by, again.
func (s *Store) PruneSignins(days int, idle time.Duration, now time.Time) (int64, error) {
	before := now.AddDate(0, 0, -days)
	var total int64
	var errs []error
	for _, t := range []struct {
		table, column string
		before        time.Time
		and           string
	}{
		{"account_sessions", "last_seen", before.Add(-idle), ""},
		{"pairings", "expires_at", before, "AND id<(SELECT MAX(id) FROM pairings)"},
		{"device_auth", "expires_at", before, "AND id<(SELECT MAX(id) FROM device_auth)"},
		{"account_enrolments", "expires_at", before, ""},
		{"recovery_codes", "used_at", before, ""},
	} {
		n, err := s.pruneBy(signinStep, t.table, t.column, t.and, t.before.UnixMilli())
		total += n
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", t.table, err))
		}
	}
	return total, errors.Join(errs...)
}

// Invite is an operator's invitation (the code itself is only returned when created).
type Invite struct {
	ID        int64      `json:"id"`
	Note      string     `json:"note"`
	CreatedAt time.Time  `json:"createdAt"`
	ExpiresAt time.Time  `json:"expiresAt"`
	UsesLeft  int        `json:"usesLeft"`
	RevokedAt *time.Time `json:"revokedAt,omitempty"`
	Handle    string     `json:"handle,omitempty"` // pinned: the only handle the invite registers ("" = any)
}

// CreateInvite creates an invite valid for ttl and uses accounts; the code (128-bit, hex) is returned once.
func (s *Store) CreateInvite(note string, ttl time.Duration, uses int) (Invite, string, error) {
	return s.CreatePinnedInvite(note, ttl, uses, "")
}

// CreatePinnedInvite is CreateInvite for one handle: an invite with a pinned handle registers that handle only, so
// it is single use. The handle must be well-formed, not reserved and not taken; "" pins nothing.
func (s *Store) CreatePinnedInvite(note string, ttl time.Duration, uses int, handle string) (Invite, string, error) {
	if uses < 1 || uses > 100 {
		return Invite{}, "", errors.New("uses: 1-100")
	}
	if ttl <= 0 || ttl > 90*24*time.Hour {
		return Invite{}, "", errors.New("expiry: up to 90 days")
	}
	if handle != "" {
		h, err := NormalizeHandle(handle)
		if err != nil {
			return Invite{}, "", err
		}
		if reservedHandles[h] {
			return Invite{}, "", errors.New("name: " + h + " is reserved")
		}
		if uses != 1 {
			return Invite{}, "", errors.New("an invite for one name is single use")
		}
		if !s.HandleAvailable(h) {
			return Invite{}, "", ErrHandleTaken
		}
		handle = h
	}
	note = strings.TrimSpace(note)
	if len(note) > 120 {
		note = note[:120]
	}
	code := RandomToken(16)
	now := time.Now()
	res, err := s.db.Exec(`INSERT INTO invites(hash,note,created_at,expires_at,uses_left,handle) VALUES(?,?,?,?,?,?)`,
		TokenHash(code), note, now.UnixMilli(), now.Add(ttl).UnixMilli(), uses, handle)
	if err != nil {
		return Invite{}, "", err
	}
	id, _ := res.LastInsertId()
	return Invite{ID: id, Note: note, CreatedAt: now.UTC(), ExpiresAt: now.Add(ttl).UTC(), UsesLeft: uses, Handle: handle}, code, nil
}

// InviteValid reports whether code is a usable invite (for showing the registration form).
func (s *Store) InviteValid(code string) bool {
	_, ok := s.InviteHandle(code)
	return ok
}

// InviteHandle reports whether code is a usable invite and returns the handle it is pinned to ("" = any).
func (s *Store) InviteHandle(code string) (string, bool) {
	if len(code) != 32 {
		return "", false
	}
	var h string
	err := s.db.QueryRow(`SELECT handle FROM invites WHERE hash=? AND revoked_at IS NULL AND expires_at>? AND uses_left>0`,
		TokenHash(code), time.Now().UnixMilli()).Scan(&h)
	return h, err == nil
}

// Invites lists invites, newest first.
func (s *Store) Invites() ([]Invite, error) {
	rows, err := s.db.Query(`SELECT id,note,created_at,expires_at,uses_left,revoked_at,handle FROM invites ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Invite{}
	for rows.Next() {
		var i Invite
		var c, e int64
		var r sql.NullInt64
		if err := rows.Scan(&i.ID, &i.Note, &c, &e, &i.UsesLeft, &r, &i.Handle); err != nil {
			return nil, err
		}
		i.CreatedAt, i.ExpiresAt = time.UnixMilli(c).UTC(), time.UnixMilli(e).UTC()
		if r.Valid {
			t := time.UnixMilli(r.Int64).UTC()
			i.RevokedAt = &t
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

// RevokeInvite makes an invite unusable.
func (s *Store) RevokeInvite(id int64) error {
	res, err := s.db.Exec(`UPDATE invites SET revoked_at=? WHERE id=? AND revoked_at IS NULL`, time.Now().UnixMilli(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNoInvite
	}
	return nil
}

// AccountLimits returns owner's limits (ok=false for owners without account limits, such as the operator).
func (s *Store) AccountLimits(owner int64) (Limits, bool) {
	l, ok, _ := s.ReadAccountLimits(owner)
	return l, ok
}

// ReadAccountLimits is AccountLimits that tells an owner without limits from limits that could not be read.
func (s *Store) ReadAccountLimits(owner int64) (Limits, bool, error) {
	var l Limits
	err := s.db.QueryRow(`SELECT max_keys,max_nodes,rate_per_min,daily_quota,monthly_bytes,max_in_flight FROM account_limits WHERE owner_id=?`, owner).
		Scan(&l.MaxKeys, &l.MaxNodes, &l.RatePerMin, &l.DailyQuota, &l.MonthlyBytes, &l.MaxInFlight)
	if errors.Is(err, sql.ErrNoRows) {
		return Limits{}, false, nil
	}
	return l, err == nil, err
}

// SetAccountLimits stores owner's limits; keys with an automatic copy of earlier ones follow them from now on.
func (s *Store) SetAccountLimits(owner int64, l Limits) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if err := insertLimits(tx, owner, l); err != nil {
		return err
	}
	if err := dropCopiedLimits(tx, owner); err != nil { // keys.go
		return err
	}
	return tx.Commit()
}

func insertLimits(x execer, owner int64, l Limits) error {
	if l.MaxKeys < 0 || l.MaxNodes < 0 || l.RatePerMin < 0 || l.DailyQuota < 0 || l.MonthlyBytes < 0 || l.MaxInFlight < 0 {
		return errors.New("limits must not be negative")
	}
	_, err := x.Exec(`INSERT INTO account_limits(owner_id,max_keys,max_nodes,rate_per_min,daily_quota,monthly_bytes,max_in_flight) VALUES(?,?,?,?,?,?,?)
		ON CONFLICT(owner_id) DO UPDATE SET max_keys=excluded.max_keys, max_nodes=excluded.max_nodes,
		rate_per_min=excluded.rate_per_min, daily_quota=excluded.daily_quota, monthly_bytes=excluded.monthly_bytes,
		max_in_flight=excluded.max_in_flight`, owner, l.MaxKeys, l.MaxNodes, l.RatePerMin, l.DailyQuota, l.MonthlyBytes, l.MaxInFlight)
	return err
}

// ActiveKeyCount counts owner's active keys of kind (client or node).
func (s *Store) ActiveKeyCount(owner int64, kind string) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM keys WHERE owner_id=? AND kind=? AND revoked_at IS NULL`, owner, kind).Scan(&n)
	return n, err
}

// AccountEvent is one entry of the account events log.
type AccountEvent struct {
	ID     int64     `json:"id"`
	TS     time.Time `json:"ts"`
	Owner  int64     `json:"owner,omitempty"`
	Actor  string    `json:"actor"`
	Event  string    `json:"event"`
	IP     string    `json:"ip"`
	Detail string    `json:"detail"`
}

// LogAccountEvent appends to the account events log (owner 0 = none, e.g. a failed sign-in of an unknown passkey).
func (s *Store) LogAccountEvent(owner int64, actor, event, ip, detail string) error {
	if len(detail) > 500 {
		detail = detail[:500]
	}
	var o any
	if owner > 0 {
		o = owner
	}
	_, err := s.db.Exec(`INSERT INTO account_events(ts,owner_id,actor,event,ip,detail) VALUES(?,?,?,?,?,?)`,
		time.Now().UnixMilli(), o, actor, event, ip, detail)
	return err
}

// AccountEvents returns the newest events of owner (0 = all owners), up to limit.
func (s *Store) AccountEvents(owner int64, limit int) ([]AccountEvent, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	q := `SELECT id,ts,COALESCE(owner_id,0),actor,event,ip,detail FROM account_events`
	args := []any{}
	if owner > 0 {
		q += ` WHERE owner_id=?`
		args = append(args, owner)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AccountEvent{}
	for rows.Next() {
		var e AccountEvent
		var ts int64
		if err := rows.Scan(&e.ID, &ts, &e.Owner, &e.Actor, &e.Event, &e.IP, &e.Detail); err != nil {
			return nil, err
		}
		e.TS = time.UnixMilli(ts).UTC()
		out = append(out, e)
	}
	return out, rows.Err()
}

// HandleAvailable reports whether h (normalized) is free: no account and no owner uses it.
func (s *Store) HandleAvailable(h string) bool {
	if reservedHandles[h] {
		return false
	}
	var n int
	if err := s.db.QueryRow(`SELECT (SELECT COUNT(*) FROM owners WHERE name=?)+(SELECT COUNT(*) FROM users WHERE handle=?)`, h, h).Scan(&n); err != nil {
		return false
	}
	return n == 0
}

// ErrKeyLimit is returned when an account already has as many active keys of a kind as its limits allow.
var ErrKeyLimit = errors.New("this account has reached its key limit; revoke a key first or ask the hub operator")

// OwnerKeys lists owner's keys, newest first (revoked ones included when all).
func (s *Store) OwnerKeys(owner int64, all bool) ([]Key, error) {
	q := `SELECT ` + keyCols + ` FROM keys WHERE owner_id=?`
	if !all {
		q += ` AND revoked_at IS NULL`
	}
	rows, err := s.db.Query(q+` ORDER BY id DESC`, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Key{}
	for rows.Next() {
		k, err := scanKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// CreateOwnerKey creates a key for an account that is on, within its limit (max, counted per kind), in one transaction, so
// two concurrent requests cannot both pass the check. nk.Owner must be set; budgets and teams are not available here.
func (s *Store) CreateOwnerKey(pepper string, nk NewKey, max int) (Key, string, error) {
	if nk.Owner <= HomeOwner {
		return Key{}, "", errors.New("owner: an account's owner id")
	}
	if nk.Team != nil || nk.MaxBudget != nil || nk.BudgetPeriod != nil || nk.TPMLimit != nil {
		return Key{}, "", errors.New("budgets and teams are set by the hub operator")
	}
	if err := ValidateNewKey(&nk); err != nil {
		return Key{}, "", err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return Key{}, "", err
	}
	defer tx.Rollback() //nolint:errcheck
	if err := accountActive(tx, nk.Owner); err != nil {
		return Key{}, "", err
	}
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM keys WHERE owner_id=? AND kind=? AND revoked_at IS NULL`, nk.Owner, nk.Kind).Scan(&n); err != nil {
		return Key{}, "", err
	}
	if n >= max {
		return Key{}, "", ErrKeyLimit
	}
	id, secret, err := insertKey(tx, pepper, nk)
	if err != nil {
		return Key{}, "", err
	}
	if err := tx.Commit(); err != nil {
		return Key{}, "", err
	}
	k, err := s.KeyByID(id)
	return k, secret, err
}

// RevokeOwnerKey revokes key id only when it belongs to owner (sql.ErrNoRows otherwise, so another owner's key
// looks exactly like a missing one).
func (s *Store) RevokeOwnerKey(owner, id int64) error {
	var o int64
	if err := s.db.QueryRow(`SELECT owner_id FROM keys WHERE id=? AND revoked_at IS NULL`, id).Scan(&o); err != nil || o != owner {
		return sql.ErrNoRows
	}
	return s.RevokeKey(id)
}

// SetOwnerKeysEnabled turns an account's keys off or on. Disabling turns off its enabled, unrevoked keys and
// remembers which; enabling turns back on only those, so a key the operator disabled on its own stays off. It
// returns how many keys changed.
func (s *Store) SetOwnerKeysEnabled(owner int64, enabled bool) (int, error) {
	if owner <= HomeOwner {
		return 0, errors.New("owner: an account's owner id")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck
	mk := fmt.Sprintf("accounts.disabledKeys.%d", owner)
	n := 0
	if !enabled {
		rows, err := tx.Query(`SELECT id FROM keys WHERE owner_id=? AND enabled=1 AND revoked_at IS NULL`, owner)
		if err != nil {
			return 0, err
		}
		var ids []string
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err == nil {
				ids = append(ids, fmt.Sprint(id))
			}
		}
		rows.Close()
		var prev string
		_ = tx.QueryRow(`SELECT v FROM meta WHERE k=?`, mk).Scan(&prev)
		if prev != "" {
			ids = append(strings.Split(prev, ","), ids...)
		}
		if err := s.setMeta(tx, mk, strings.Join(ids, ",")); err != nil {
			return 0, err
		}
		res, err := tx.Exec(`UPDATE keys SET enabled=0 WHERE owner_id=? AND revoked_at IS NULL AND enabled=1`, owner)
		if err != nil {
			return 0, err
		}
		k, _ := res.RowsAffected()
		n = int(k)
	} else {
		var list string
		_ = tx.QueryRow(`SELECT v FROM meta WHERE k=?`, mk).Scan(&list)
		for _, id := range strings.Split(list, ",") {
			if id == "" {
				continue
			}
			res, err := tx.Exec(`UPDATE keys SET enabled=1 WHERE id=? AND owner_id=? AND revoked_at IS NULL`, id, owner)
			if err != nil {
				return 0, err
			}
			k, _ := res.RowsAffected()
			n += int(k)
		}
		if _, err := tx.Exec(`DELETE FROM meta WHERE k=?`, mk); err != nil {
			return 0, err
		}
	}
	return n, tx.Commit()
}
