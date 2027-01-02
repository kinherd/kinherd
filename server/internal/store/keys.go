// SPDX-License-Identifier: Apache-2.0

package store

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/credits"
)

// Key kinds.
const (
	KindClient = "client"
	KindNode   = "node"
)

// SecretPrefix starts every generated secret, so leaked keys are easy to grep for.
const SecretPrefix = "sk-aigw-"

// Key is a virtual key (never holds the secret).
type Key struct {
	ID         int64      `json:"id"`
	Name       string     `json:"name"`
	Kind       string     `json:"kind"`
	Prefix     string     `json:"prefix"`
	Scopes     []string   `json:"scopes"`
	RatePerMin int        `json:"ratePerMinute"`
	DailyQuota int        `json:"dailyQuota"`
	Enabled    bool       `json:"enabled"`
	CreatedAt  time.Time  `json:"createdAt"`
	LastUsedAt *time.Time `json:"lastUsedAt"`
	RevokedAt  *time.Time `json:"revokedAt"`
	// Marketplace: the owner the key belongs to, and a client key's default buyer controls.
	Owner    int64          `json:"owner"`
	Routing  string         `json:"routing"`
	MaxPrice *credits.Micro `json:"maxPrice"` // nil = no limit
	// Reach: which owners' nodes a key's requests may run on: "own" (default, its owner's nodes only) or "market"
	// (also other owners' market listings, only while the hub's marketplace is on).
	Reach string `json:"reach"`
	// Local: local only (docs/SERVER.md, "Local only"): the hub serves the key's requests only on a path that
	// never leaves the owner's LAN (no Cloudflare / public URL hop, no cloud provider) and refuses the rest with
	// 409 not_local.
	Local bool `json:"local"`
	// Shared: the key may also use devices other accounts share with its owner in a trusted group
	// (docs/GROUPS.md); off by default, own devices always come first.
	Shared bool `json:"shared"`
	// Limits: team, spend cap and token limit (budget.go); nil when the key has none.
	Limits *KeyLimits `json:"limits,omitempty"`
}

// NewKey is what an admin asks for.
type NewKey struct {
	Name       string         `json:"name"`
	Kind       string         `json:"kind"`
	Scopes     []string       `json:"scopes"`
	RatePerMin int            `json:"ratePerMinute"`
	DailyQuota int            `json:"dailyQuota"`
	Owner      int64          `json:"owner,omitempty"`   // default 1 ("home")
	Routing    string         `json:"routing,omitempty"` // cheapest | fastest | balanced (default)
	MaxPrice   *credits.Micro `json:"maxPrice,omitempty"`
	Reach      string         `json:"reach,omitempty"`  // own (default) | market
	Local      bool           `json:"local,omitempty"`  // local only (default false)
	Shared     bool           `json:"shared,omitempty"` // may use devices shared in trusted groups (default false)
	// Budgets and teams (budget.go): optional at creation, changed later with PUT /v1/admin/keys/{id}/limits.
	Team         *int64         `json:"team,omitempty"`
	MaxBudget    *credits.Micro `json:"maxBudget,omitempty"`
	BudgetPeriod *string        `json:"budgetPeriod,omitempty"`
	TPMLimit     *int           `json:"tpmLimit,omitempty"`
}

func (nk NewKey) limits() (KeyLimitsInput, bool) {
	in := KeyLimitsInput{Team: nk.Team, MaxBudget: nk.MaxBudget, BudgetPeriod: nk.BudgetPeriod, TPMLimit: nk.TPMLimit}
	return in, in.Team != nil || in.MaxBudget != nil || in.BudgetPeriod != nil || in.TPMLimit != nil
}

// ErrNameTaken is returned when an active key already has the name.
var ErrNameTaken = errors.New("an active key with this name already exists")

// Hash is HMAC-SHA256(pepper, secret) in hex: what is stored and looked up. Without the pepper (kept outside the
// database) a stolen database cannot be used to check guessed keys.
func Hash(pepper, secret string) string {
	m := hmac.New(sha256.New, []byte(pepper))
	m.Write([]byte(secret))
	return hex.EncodeToString(m.Sum(nil))
}

const alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

// GenerateSecret returns sk-aigw-<43 base62 chars> (≈256 bits).
func GenerateSecret() (string, error) {
	var sb strings.Builder
	sb.WriteString(SecretPrefix)
	max := big.NewInt(int64(len(alphabet)))
	for i := 0; i < 43; i++ {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", err
		}
		sb.WriteByte(alphabet[n.Int64()])
	}
	return sb.String(), nil
}

// ValidateNewKey normalises and checks a request.
func ValidateNewKey(k *NewKey) error {
	k.Name = strings.TrimSpace(k.Name)
	if !validName(k.Name) {
		return errors.New("name: 1-64 characters from A-Z a-z 0-9 . _ -")
	}
	if k.Kind == "" {
		k.Kind = KindClient
	}
	if k.Kind != KindClient && k.Kind != KindNode {
		return errors.New(`kind: "client" or "node"`)
	}
	if len(k.Scopes) == 0 {
		k.Scopes = []string{"*"}
	}
	if len(k.Scopes) > 64 {
		return errors.New("scopes: at most 64")
	}
	for i, s := range k.Scopes {
		s = strings.TrimSpace(s)
		if s == "" || len(s) > 128 || strings.ContainsAny(s, " \t\r\n") {
			return fmt.Errorf("scopes[%d]: a model id or glob such as clip-* or provider/* (no spaces)", i)
		}
		k.Scopes[i] = s
	}
	if k.RatePerMin < 0 || k.RatePerMin > 100000 {
		return errors.New("ratePerMinute: 0 (hub default) to 100000")
	}
	if k.DailyQuota < 0 || k.DailyQuota > 100000000 {
		return errors.New("dailyQuota: 0 (unlimited) to 100000000")
	}
	if k.Owner == 0 {
		k.Owner = HomeOwner
	}
	if k.Owner < 0 {
		return errors.New("owner: an owner id")
	}
	if k.Routing == "" {
		k.Routing = RoutingBalanced
	}
	if !ValidRouting(k.Routing) {
		return errors.New(`routing: "cheapest", "fastest" or "balanced"`)
	}
	if k.Reach == "" {
		k.Reach = ReachOwn
	}
	if !ValidReach(k.Reach) {
		return errors.New(`reach: "own" or "market"`)
	}
	if k.MaxPrice != nil && (*k.MaxPrice < 0 || *k.MaxPrice > credits.Max) {
		return errors.New("maxPrice: 0 or more credits")
	}
	return nil
}

// Routing preferences of a buyer.
const (
	RoutingCheapest = "cheapest"
	RoutingFastest  = "fastest"
	RoutingBalanced = "balanced"
)

// Reach of a key: whose nodes its requests may run on.
const (
	ReachOwn    = "own"    // the key owner's nodes only (default)
	ReachMarket = "market" // also other owners' market listings, while the marketplace is on
)

// ValidReach reports whether r is a key reach.
func ValidReach(r string) bool { return r == ReachOwn || r == ReachMarket }

// ValidRouting reports whether r is a routing preference.
func ValidRouting(r string) bool {
	return r == RoutingCheapest || r == RoutingFastest || r == RoutingBalanced
}

func validName(s string) bool {
	if len(s) < 1 || len(s) > 64 {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// CreateKey stores a new key and returns it with its secret, which is never stored or shown again.
func (s *Store) CreateKey(pepper string, nk NewKey) (Key, string, error) {
	if err := ValidateNewKey(&nk); err != nil {
		return Key{}, "", err
	}
	tx, err := s.db.Begin() // the key and its limits together: never an active key without its cap
	if err != nil {
		return Key{}, "", err
	}
	defer tx.Rollback() //nolint:errcheck
	if err := ownerExists(tx, nk.Owner); err != nil {
		return Key{}, "", fmt.Errorf("owner: no owner with id %d", nk.Owner)
	}
	id, secret, err := insertKey(tx, pepper, nk)
	if err != nil {
		return Key{}, "", err
	}
	if lim, ok := nk.limits(); ok {
		if _, err := setKeyLimits(tx, id, lim); err != nil {
			return Key{}, "", err
		}
	}
	if err := tx.Commit(); err != nil {
		return Key{}, "", err
	}
	k, err := s.KeyByID(id)
	if err == nil {
		ks := []Key{k}
		s.attachLimits(ks)
		k = ks[0]
	}
	return k, secret, err
}

// insertKey writes the row of a validated key and returns its id and secret.
func insertKey(x execer, pepper string, nk NewKey) (int64, string, error) {
	secret, err := GenerateSecret()
	if err != nil {
		return 0, "", err
	}
	scopes, _ := json.Marshal(nk.Scopes)
	prefix := secret[:len(SecretPrefix)+4]
	if nk.Reach == "" {
		nk.Reach = ReachOwn
	}
	var maxPrice any
	if nk.MaxPrice != nil {
		maxPrice = int64(*nk.MaxPrice)
	}
	res, err := x.Exec(`INSERT INTO keys(name,kind,prefix,hash,scopes,rate_per_min,daily_quota,enabled,created_at,owner_id,routing,max_price,reach,local,shared)
		VALUES(?,?,?,?,?,?,?,1,?,?,?,?,?,?,?)`,
		nk.Name, nk.Kind, prefix, Hash(pepper, secret), string(scopes), nk.RatePerMin, nk.DailyQuota, time.Now().UTC().UnixMilli(), nk.Owner,
		nk.Routing, maxPrice, nk.Reach, boolInt(nk.Local), boolInt(nk.Shared))
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return 0, "", ErrNameTaken
		}
		return 0, "", err
	}
	id, _ := res.LastInsertId()
	return id, secret, nil
}

// dropCopiedLimits takes the rate and quota off the client keys that only have an automatic copy of their account's
// limits, so the account's present ones hold for them (auth/limits.go). Earlier hubs wrote that copy into every key made
// on the account page, which offers no choice, and logged the key there as key-created. That entry is what tells such a
// key from one that an operator gave limits or that was imported: the numbers alone cannot, they may be equal by choice.
// A key without the entry (also when it was pruned) keeps its limits.
func dropCopiedLimits(x execer, owner int64) error {
	_, err := x.Exec(`UPDATE keys SET rate_per_min=0, daily_quota=0
		WHERE owner_id=?1 AND kind='client' AND revoked_at IS NULL AND (rate_per_min<>0 OR daily_quota<>0) AND EXISTS (
			SELECT 1 FROM account_events e JOIN users u ON u.owner_id=e.owner_id
			WHERE e.owner_id=?1 AND e.event='key-created' AND u.handle||'.'||e.detail=keys.name
				AND e.ts BETWEEN keys.created_at AND keys.created_at+60000)`, owner)
	return err
}

// BrowserKeyName names the row of BrowserKey. ValidateNewKey refuses the space, so no key can be given this name.
func BrowserKeyName(handle string) string { return handle + ".browser page" }

// BrowserKey is the row under which the requests that an account sends from its page in the browser are limited,
// counted and logged; it is made at the first use. It is no key: the row is revoked from the start, so that it takes none of
// the account's keys and is in no list of active keys, also not in the export's (its usage is exported like that of any key),
// and its hash is the HMAC of no secret.
// It belongs to owner always: a row that was given to another owner comes back here.
func (s *Store) BrowserKey(owner int64, handle string) (Key, error) {
	if owner <= HomeOwner {
		return Key{}, errors.New("owner: an account's owner id")
	}
	hash := fmt.Sprintf("browser page of owner %d", owner) // unique: two requests at once make one row
	read := func() (Key, error) {
		return scanKey(s.db.QueryRow(`SELECT `+keyCols+` FROM keys WHERE hash=? AND owner_id=?`, hash, owner))
	}
	if k, err := read(); !errors.Is(err, sql.ErrNoRows) {
		return k, err
	}
	now := time.Now().UnixMilli()
	if _, err := s.db.Exec(`INSERT INTO keys(name,kind,prefix,hash,scopes,enabled,created_at,revoked_at,owner_id)
		VALUES(?,?,'',?,'["*"]',0,?,?,?) ON CONFLICT(hash) DO UPDATE SET owner_id=excluded.owner_id`,
		BrowserKeyName(handle), KindClient, hash, now, now, owner); err != nil {
		return Key{}, err
	}
	return read()
}

const keyCols = `id,name,kind,prefix,scopes,rate_per_min,daily_quota,enabled,created_at,last_used_at,revoked_at,owner_id,routing,max_price,reach,local,shared`

func scanKey(row interface{ Scan(...any) error }) (Key, error) {
	var k Key
	var scopes string
	var enabled, local, shared int
	var created int64
	var last, revoked, maxPrice sql.NullInt64
	if err := row.Scan(&k.ID, &k.Name, &k.Kind, &k.Prefix, &scopes, &k.RatePerMin, &k.DailyQuota, &enabled, &created, &last, &revoked,
		&k.Owner, &k.Routing, &maxPrice, &k.Reach, &local, &shared); err != nil {
		return k, err
	}
	if maxPrice.Valid {
		m := credits.Micro(maxPrice.Int64)
		k.MaxPrice = &m
	}
	_ = json.Unmarshal([]byte(scopes), &k.Scopes)
	k.Enabled = enabled == 1
	k.Local = local == 1
	k.Shared = shared == 1
	k.CreatedAt = time.UnixMilli(created).UTC()
	if last.Valid {
		t := time.UnixMilli(last.Int64).UTC()
		k.LastUsedAt = &t
	}
	if revoked.Valid {
		t := time.UnixMilli(revoked.Int64).UTC()
		k.RevokedAt = &t
	}
	return k, nil
}

// KeyByHash finds an enabled, unrevoked key by its hash; sql.ErrNoRows when there is none.
func (s *Store) KeyByHash(hash string) (Key, error) {
	return scanKey(s.db.QueryRow(`SELECT `+keyCols+` FROM keys WHERE hash=? AND enabled=1 AND revoked_at IS NULL`, hash))
}

// KeyByID returns any key by id.
func (s *Store) KeyByID(id int64) (Key, error) {
	return scanKey(s.db.QueryRow(`SELECT `+keyCols+` FROM keys WHERE id=?`, id))
}

// ListKeys returns all keys, newest first (revoked ones included when all).
func (s *Store) ListKeys(all bool) ([]Key, error) {
	q := `SELECT ` + keyCols + ` FROM keys`
	if !all {
		q += ` WHERE revoked_at IS NULL`
	}
	rows, err := s.db.Query(q + ` ORDER BY id DESC`)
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
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	s.attachLimits(out)
	return out, nil
}

// KeySeen moves a key's last_used_at forward to t (never back). Node keys record their node's last connect,
// heartbeat or disconnect here, so "last seen" outlives the connection and a hub restart.
func (s *Store) KeySeen(id int64, t time.Time) error {
	ts := t.UnixMilli()
	_, err := s.db.Exec(`UPDATE keys SET last_used_at=? WHERE id=? AND (last_used_at IS NULL OR last_used_at<?)`, ts, id, ts)
	return err
}

// RevokeKey disables a key for good. It returns sql.ErrNoRows if the key does not exist or is already revoked.
func (s *Store) RevokeKey(id int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	now := time.Now()
	res, err := tx.Exec(`UPDATE keys SET enabled=0, revoked_at=? WHERE id=? AND revoked_at IS NULL`, now.UnixMilli(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	if err := withdrawKeyOptins(tx, id, now); err != nil { // provision.go: a removed device serves no request
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	_, _ = s.db.Exec(`DELETE FROM node_probes WHERE key_id=?`, id) // a revoked node's device probe goes with it
	return nil
}

// KeyMarket changes a key's owner and buyer controls (nil fields are left as they are; clearMaxPrice removes the
// limit).
type KeyMarket struct {
	Owner         *int64         `json:"owner"`
	Routing       *string        `json:"routing"`
	MaxPrice      *credits.Micro `json:"maxPrice"`
	ClearMaxPrice bool           `json:"clearMaxPrice"`
	Reach         *string        `json:"reach"` // own | market
	Local         *bool          `json:"local"` // local only
}

// UpdateKeyMarket applies u to key id.
func (s *Store) UpdateKeyMarket(id int64, u KeyMarket) (Key, error) {
	tx, err := s.db.Begin() // read and write under the write lock, or two changes at once lose one
	if err != nil {
		return Key{}, err
	}
	defer tx.Rollback() //nolint:errcheck
	k, err := scanKey(tx.QueryRow(`SELECT `+keyCols+` FROM keys WHERE id=?`, id))
	if err != nil {
		return k, err
	}
	if u.Owner != nil {
		if err := ownerExists(tx, *u.Owner); err != nil {
			return k, fmt.Errorf("owner: no owner with id %d", *u.Owner)
		}
		k.Owner = *u.Owner
	}
	if u.Routing != nil {
		if !ValidRouting(*u.Routing) {
			return k, errors.New(`routing: "cheapest", "fastest" or "balanced"`)
		}
		k.Routing = *u.Routing
	}
	if u.Reach != nil {
		if !ValidReach(*u.Reach) {
			return k, errors.New(`reach: "own" or "market"`)
		}
		k.Reach = *u.Reach
	}
	if u.Local != nil {
		k.Local = *u.Local
	}
	if u.MaxPrice != nil {
		if *u.MaxPrice < 0 || *u.MaxPrice > credits.Max {
			return k, errors.New("maxPrice: 0 or more credits")
		}
		k.MaxPrice = u.MaxPrice
	}
	if u.ClearMaxPrice {
		k.MaxPrice = nil
	}
	var mp any
	if k.MaxPrice != nil {
		mp = int64(*k.MaxPrice)
	}
	if _, err := tx.Exec(`UPDATE keys SET owner_id=?, routing=?, max_price=?, reach=?, local=? WHERE id=?`, k.Owner, k.Routing, mp, k.Reach, boolInt(k.Local), id); err != nil {
		return k, err
	}
	if err := tx.Commit(); err != nil {
		return k, err
	}
	return s.KeyByID(id)
}

// KeyOwner returns the owner of key id (HomeOwner for 0, the configured admin key).
func (s *Store) KeyOwner(id int64) (int64, error) {
	if id == 0 {
		return HomeOwner, nil
	}
	var o int64
	err := s.db.QueryRow(`SELECT owner_id FROM keys WHERE id=?`, id).Scan(&o)
	return o, err
}

// NodeOwner returns the owner of the active node key named name (a node's name is its key's name);
// sql.ErrNoRows when there is none.
func (s *Store) NodeOwner(name string) (int64, error) {
	var o int64
	err := s.db.QueryRow(`SELECT owner_id FROM keys WHERE name=? AND kind='node' AND revoked_at IS NULL`, name).Scan(&o)
	return o, err
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
