// SPDX-License-Identifier: Apache-2.0

package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/credits"
)

// The credits marketplace (docs/MARKETPLACE.md): owners (accounts inside the hub), listings (an owner's price for one
// model on one of its nodes) and a double-entry, append-only ledger with holds.
//
// Ledger accounts: one wallet per owner, the platform fee account, the holds account (credits reserved for requests
// in flight or tickets not yet settled) and the issuance account (the source of admin grants: its balance is minus
// everything ever granted). Every transaction's entries sum to zero; no account but issuance may go below zero, which
// the database enforces with a CHECK constraint, so a reservation can never overdraw a wallet even under concurrency.
const marketSchema = `
CREATE TABLE IF NOT EXISTS owners (
  id         INTEGER PRIMARY KEY,
  name       TEXT NOT NULL UNIQUE,
  created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS listings (
  id            INTEGER PRIMARY KEY,
  owner_id      INTEGER NOT NULL REFERENCES owners(id),
  node          TEXT NOT NULL,
  model         TEXT NOT NULL,
  price         INTEGER NOT NULL CHECK (price >= 0),
  price_per_sec INTEGER NOT NULL DEFAULT 0 CHECK (price_per_sec >= 0),
  enabled       INTEGER NOT NULL DEFAULT 1,
  visibility    TEXT NOT NULL CHECK (visibility IN ('private','market')),
  updated_at    INTEGER NOT NULL,
  UNIQUE (node, model)
);
CREATE INDEX IF NOT EXISTS listings_model ON listings(model);

CREATE TABLE IF NOT EXISTS ledger_accounts (
  id       INTEGER PRIMARY KEY,
  kind     TEXT NOT NULL CHECK (kind IN ('wallet','platform','holds','issuance','pending')),
  owner_id INTEGER NOT NULL DEFAULT 0,
  balance  INTEGER NOT NULL DEFAULT 0 CHECK (kind = 'issuance' OR balance >= 0),
  UNIQUE (kind, owner_id)
);

CREATE TABLE IF NOT EXISTS ledger_tx (
  id         INTEGER PRIMARY KEY,
  kind       TEXT NOT NULL CHECK (kind IN ('grant','reserve','capture','refund','adjust','mature','reverse')),
  ref        TEXT NOT NULL UNIQUE,
  hold_id    INTEGER,
  memo       TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS ledger_entries (
  id         INTEGER PRIMARY KEY,
  tx_id      INTEGER NOT NULL REFERENCES ledger_tx(id),
  account_id INTEGER NOT NULL REFERENCES ledger_accounts(id),
  amount     INTEGER NOT NULL,
  created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS ledger_entries_account ON ledger_entries(account_id, id);

CREATE TABLE IF NOT EXISTS holds (
  id            INTEGER PRIMARY KEY,
  ref           TEXT NOT NULL UNIQUE,
  base_ref      TEXT NOT NULL,
  buyer_owner   INTEGER NOT NULL,
  key_id        INTEGER NOT NULL,
  key_name      TEXT NOT NULL,
  model         TEXT NOT NULL,
  source        TEXT NOT NULL CHECK (source IN ('relay','direct')),
  amount        INTEGER NOT NULL CHECK (amount > 0),
  fee_bps       INTEGER NOT NULL,
  state         TEXT NOT NULL CHECK (state IN ('held','captured','refunded')),
  created_at    INTEGER NOT NULL,
  expires_at    INTEGER NOT NULL,
  settled_at    INTEGER,
  seller_owner  INTEGER NOT NULL DEFAULT 0,
  node          TEXT NOT NULL DEFAULT '',
  listing_id    INTEGER NOT NULL DEFAULT 0,
  base_price    INTEGER NOT NULL DEFAULT 0,
  per_sec       INTEGER NOT NULL DEFAULT 0,
  captured      INTEGER NOT NULL DEFAULT 0,
  fee           INTEGER NOT NULL DEFAULT 0,
  uses          INTEGER NOT NULL DEFAULT 1,
  unit          INTEGER NOT NULL DEFAULT 0,
  consumed      INTEGER NOT NULL DEFAULT 0,
  charged_uses  INTEGER NOT NULL DEFAULT 0,
  unverified    INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS holds_base ON holds(base_ref);
CREATE INDEX IF NOT EXISTS holds_open ON holds(state, expires_at);
CREATE INDEX IF NOT EXISTS holds_seller ON holds(seller_owner, created_at);
CREATE INDEX IF NOT EXISTS holds_buyer ON holds(buyer_owner, created_at);
`

// HomeOwner is owner #1, the hub operator: the admin key and every key that existed before owners.
const HomeOwner int64 = 1

// Listing visibilities.
const (
	VisibilityPrivate = "private" // only the owner's own keys
	VisibilityMarket  = "market"  // any owner's client keys
)

// Hold states.
const (
	HoldHeld     = "held"
	HoldCaptured = "captured"
	HoldRefunded = "refunded"
)

// Hold sources.
const (
	HoldRelay  = "relay"
	HoldDirect = "direct"
)

// Ledger errors.
var (
	ErrInsufficient = errors.New("insufficient credits")
	ErrDuplicate    = errors.New("already recorded")
	ErrNotHeld      = errors.New("hold already settled")
)

func (s *Store) seedMarket() error {
	now := time.Now().UnixMilli()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT OR IGNORE INTO owners(id,name,created_at) VALUES(1,'home',?)`, []any{now}},
		{`INSERT OR IGNORE INTO ledger_accounts(kind,owner_id) VALUES('issuance',0),('platform',0),('holds',0),('wallet',1)`, nil},
	} {
		if _, err := s.db.Exec(q.sql, q.args...); err != nil {
			return err
		}
	}
	return nil
}

// Owner is an account inside the hub that owns keys, nodes, listings and a wallet.
type Owner struct {
	ID        int64         `json:"id"`
	Name      string        `json:"name"`
	CreatedAt time.Time     `json:"createdAt"`
	Balance   credits.Micro `json:"balance"`
	Held      credits.Micro `json:"held"`
	Keys      int           `json:"keys"`
}

// ErrOwnerExists is returned when the owner name is taken.
var ErrOwnerExists = errors.New("an owner with this name already exists")

// CreateOwner adds an owner (and its wallet).
func (s *Store) CreateOwner(name string) (Owner, error) {
	name = strings.TrimSpace(name)
	if !validName(name) {
		return Owner{}, errors.New("name: 1-64 characters from A-Z a-z 0-9 . _ -")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return Owner{}, err
	}
	defer tx.Rollback() //nolint:errcheck
	res, err := tx.Exec(`INSERT INTO owners(name,created_at) VALUES(?,?)`, name, time.Now().UnixMilli())
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return Owner{}, ErrOwnerExists
		}
		return Owner{}, err
	}
	id, _ := res.LastInsertId()
	if _, err := tx.Exec(`INSERT OR IGNORE INTO ledger_accounts(kind,owner_id) VALUES('wallet',?)`, id); err != nil {
		return Owner{}, err
	}
	if err := tx.Commit(); err != nil {
		return Owner{}, err
	}
	return s.Owner(id)
}

const ownerSelect = `SELECT o.id, o.name, o.created_at,
	COALESCE((SELECT balance FROM ledger_accounts a WHERE a.kind='wallet' AND a.owner_id=o.id),0),
	COALESCE((SELECT SUM(amount-captured) FROM holds h WHERE h.buyer_owner=o.id AND h.state='held'),0),
	(SELECT COUNT(*) FROM keys k WHERE k.owner_id=o.id AND k.revoked_at IS NULL)
	FROM owners o`

func scanOwner(row interface{ Scan(...any) error }) (Owner, error) {
	var o Owner
	var created, bal, held int64
	if err := row.Scan(&o.ID, &o.Name, &created, &bal, &held, &o.Keys); err != nil {
		return o, err
	}
	o.CreatedAt, o.Balance, o.Held = time.UnixMilli(created).UTC(), credits.Micro(bal), credits.Micro(held)
	return o, nil
}

// Owner returns one owner; sql.ErrNoRows when there is none.
func (s *Store) Owner(id int64) (Owner, error) {
	return scanOwner(s.db.QueryRow(ownerSelect+` WHERE o.id=?`, id))
}

// Owners lists every owner by id.
func (s *Store) Owners() ([]Owner, error) {
	rows, err := s.db.Query(ownerSelect + ` ORDER BY o.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Owner{}
	for rows.Next() {
		o, err := scanOwner(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// Listing is an owner's offer of one model on one of its nodes.
type Listing struct {
	ID         int64         `json:"id"`
	Owner      int64         `json:"owner"`
	Node       string        `json:"node"`
	Model      string        `json:"model"`
	Price      credits.Micro `json:"price"`          // per request
	PerSecond  credits.Micro `json:"pricePerSecond"` // per second of node time, on top (0 = none)
	Enabled    bool          `json:"enabled"`
	Visibility string        `json:"visibility"`
	UpdatedAt  time.Time     `json:"updatedAt"`
}

const listingCols = `id,owner_id,node,model,price,price_per_sec,enabled,visibility,updated_at`

func scanListing(row interface{ Scan(...any) error }) (Listing, error) {
	var l Listing
	var price, per, upd int64
	var en int
	if err := row.Scan(&l.ID, &l.Owner, &l.Node, &l.Model, &price, &per, &en, &l.Visibility, &upd); err != nil {
		return l, err
	}
	l.Price, l.PerSecond, l.Enabled, l.UpdatedAt = credits.Micro(price), credits.Micro(per), en == 1, time.UnixMilli(upd).UTC()
	return l, nil
}

func (s *Store) listings(where string, args ...any) ([]Listing, error) {
	rows, err := s.db.Query(`SELECT `+listingCols+` FROM listings WHERE `+where+` ORDER BY node, model`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Listing{}
	for rows.Next() {
		l, err := scanListing(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// ListingsForModel returns every listing of model id.
func (s *Store) ListingsForModel(model string) ([]Listing, error) {
	return s.listings(`model=?`, model)
}

// ListingsForOwner returns an owner's listings.
func (s *Store) ListingsForOwner(owner int64) ([]Listing, error) {
	return s.listings(`owner_id=?`, owner)
}

// AllListings returns every listing.
func (s *Store) AllListings() ([]Listing, error) { return s.listings(`1=1`) }

// MarketListings returns every enabled market listing.
func (s *Store) MarketListings() ([]Listing, error) {
	return s.listings(`enabled=1 AND visibility='market'`)
}

// UpsertListing creates or replaces the listing of (l.Node, l.Model), owned by l.Owner.
func (s *Store) UpsertListing(l Listing) (Listing, error) {
	if l.Visibility != VisibilityPrivate && l.Visibility != VisibilityMarket {
		return l, errors.New(`visibility: "private" or "market"`)
	}
	if l.Price < 0 || l.PerSecond < 0 || l.Price > credits.Max || l.PerSecond > credits.Max {
		return l, errors.New("price: 0 or more credits")
	}
	en := 0
	if l.Enabled {
		en = 1
	}
	_, err := s.db.Exec(`INSERT INTO listings(owner_id,node,model,price,price_per_sec,enabled,visibility,updated_at) VALUES(?,?,?,?,?,?,?,?)
		ON CONFLICT(node,model) DO UPDATE SET owner_id=excluded.owner_id, price=excluded.price, price_per_sec=excluded.price_per_sec,
		enabled=excluded.enabled, visibility=excluded.visibility, updated_at=excluded.updated_at`,
		l.Owner, l.Node, l.Model, int64(l.Price), int64(l.PerSecond), en, l.Visibility, time.Now().UnixMilli())
	if err != nil {
		return l, err
	}
	return scanListing(s.db.QueryRow(`SELECT `+listingCols+` FROM listings WHERE node=? AND model=?`, l.Node, l.Model))
}

// --- ledger ---

type leg struct {
	account int64
	amount  int64
}

func accountID(tx *sql.Tx, kind string, owner int64) (int64, error) {
	if _, err := tx.Exec(`INSERT OR IGNORE INTO ledger_accounts(kind,owner_id) VALUES(?,?)`, kind, owner); err != nil {
		return 0, err
	}
	var id int64
	err := tx.QueryRow(`SELECT id FROM ledger_accounts WHERE kind=? AND owner_id=?`, kind, owner).Scan(&id)
	return id, err
}

// post appends one balanced transaction. A leg that would take a non-issuance account below zero fails the whole
// transaction with ErrInsufficient; a reused ref fails it with ErrDuplicate.
func post(tx *sql.Tx, kind, ref string, holdID int64, memo string, now int64, legs []leg) error {
	_, err := postTx(tx, kind, ref, holdID, memo, now, legs)
	return err
}

// postTx is post that also returns the new ledger_tx id (the credits entries point at it).
func postTx(tx *sql.Tx, kind, ref string, holdID int64, memo string, now int64, legs []leg) (int64, error) {
	var sum int64
	for _, l := range legs {
		sum += l.amount
	}
	if sum != 0 {
		return 0, fmt.Errorf("ledger: unbalanced transaction %s (%d)", ref, sum)
	}
	var hold any
	if holdID != 0 {
		hold = holdID
	}
	res, err := tx.Exec(`INSERT INTO ledger_tx(kind,ref,hold_id,memo,created_at) VALUES(?,?,?,?,?)`, kind, ref, hold, memo, now)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return 0, ErrDuplicate
		}
		return 0, err
	}
	txID, _ := res.LastInsertId()
	for _, l := range legs {
		if l.amount == 0 {
			continue
		}
		if _, err := tx.Exec(`UPDATE ledger_accounts SET balance=balance+? WHERE id=?`, l.amount, l.account); err != nil {
			if strings.Contains(err.Error(), "CHECK") {
				return 0, ErrInsufficient
			}
			return 0, err
		}
		if _, err := tx.Exec(`INSERT INTO ledger_entries(tx_id,account_id,amount,created_at) VALUES(?,?,?,?)`, txID, l.account, l.amount, now); err != nil {
			return 0, err
		}
	}
	return txID, nil
}

func (s *Store) ledgerTx(f func(tx *sql.Tx) error) error {
	s.ledgerMu.Lock()
	defer s.ledgerMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// Grant tops up an owner's wallet from the issuance account (admin, no payment). ref makes it idempotent: a
// second grant with the same ref is ErrDuplicate and changes nothing. It writes the same grant entry (tag
// operator) and credits.granted event as GrantCredits.
func (s *Store) Grant(owner int64, amount credits.Micro, ref, memo string) error {
	if amount <= 0 || amount > credits.Max {
		return errors.New("credits: more than 0")
	}
	if _, err := s.Owner(owner); err != nil {
		return fmt.Errorf("owner: no owner with id %d", owner)
	}
	return s.ledgerTx(func(tx *sql.Tx) error {
		_, dup, err := grantTx(tx, CreditGrant{Owner: owner, Amount: amount, Ref: ref, Tag: credits.TagOperator, Memo: memo, Actor: "admin"}, time.Now())
		if err == nil && dup {
			return ErrDuplicate
		}
		return err
	})
}

// HoldRequest reserves credits for one request (relay) or one ticket (direct).
type HoldRequest struct {
	Ref, BaseRef      string // unique ref of this attempt; base ref groups retries of one request id
	Buyer             int64
	KeyID             int64
	KeyName, Model    string
	Source            string
	Amount            credits.Micro
	FeeBps            int64
	ExpiresAt         time.Time
	Seller            int64 // direct holds: known up front
	Node              string
	Listing           int64
	BasePrice, PerSec credits.Micro
	// Uses is how many requests the hold covers (multi-use direct tickets; 0 or 1 = one). Amount = Unit × Uses.
	Uses int
	Unit credits.Micro
	// Price-table holds (docs/CREDITS.md): the request's size class, the table version priced from, and the
	// node's key id when the node is known at reserve time (a sealed request is addressed to one node).
	SizeClass    credits.SizeClass
	PriceVersion string
	NodeKey      int64
	// EarnPolicy, on a credit hold with a known seller, checks the seller's freezes and earn caps in the same
	// transaction as the reservation, counting the earn of the seller's other holds still running: ErrEarnCap or
	// ErrEarnFrozen when the request could not be paid to the seller, so it is refused before it runs.
	EarnPolicy *credits.EarnPolicy
}

// Hold is a reservation and how it was settled.
type Hold struct {
	ID                   int64
	Ref, BaseRef         string
	Buyer, KeyID         int64
	KeyName, Model       string
	Source, State        string
	Amount               credits.Micro
	FeeBps               int64
	CreatedAt, ExpiresAt time.Time
	SettledAt            *time.Time
	Seller               int64
	Node                 string
	Listing              int64
	BasePrice, PerSec    credits.Micro
	Captured, Fee        credits.Micro
	Uses, Consumed       int
	ChargedUses          int
	Unverified           int // uses the node reported without a valid buyer receipt (never charged)
	Unit                 credits.Micro
	// Credit holds (docs/CREDITS.md): size class ("" = a listing-priced hold), price table version, node key.
	SizeClass    credits.SizeClass
	PriceVersion string
	NodeKey      int64
}

// Remaining is what is still reserved.
func (h Hold) Remaining() credits.Micro { return h.Amount - h.Captured }

const holdCols = `id,ref,base_ref,buyer_owner,key_id,key_name,model,source,amount,fee_bps,state,created_at,expires_at,settled_at,seller_owner,node,
	listing_id,base_price,per_sec,captured,fee,uses,unit,consumed,charged_uses,unverified,size_class,price_version,node_key`

func scanHold(row interface{ Scan(...any) error }) (Hold, error) {
	var h Hold
	var amount, base, per, capt, fee, created, exp, unit int64
	var settled sql.NullInt64
	var size string
	if err := row.Scan(&h.ID, &h.Ref, &h.BaseRef, &h.Buyer, &h.KeyID, &h.KeyName, &h.Model, &h.Source, &amount, &h.FeeBps, &h.State, &created, &exp,
		&settled, &h.Seller, &h.Node, &h.Listing, &base, &per, &capt, &fee, &h.Uses, &unit, &h.Consumed, &h.ChargedUses, &h.Unverified,
		&size, &h.PriceVersion, &h.NodeKey); err != nil {
		return h, err
	}
	h.SizeClass = credits.SizeClass(size)
	h.Unit = credits.Micro(unit)
	h.Amount, h.BasePrice, h.PerSec, h.Captured, h.Fee = credits.Micro(amount), credits.Micro(base), credits.Micro(per), credits.Micro(capt), credits.Micro(fee)
	h.CreatedAt, h.ExpiresAt = time.UnixMilli(created).UTC(), time.UnixMilli(exp).UTC()
	if settled.Valid {
		t := time.UnixMilli(settled.Int64).UTC()
		h.SettledAt = &t
	}
	return h, nil
}

// HoldByRef returns the hold with ref; sql.ErrNoRows when there is none.
func (s *Store) HoldByRef(ref string) (Hold, error) {
	return scanHold(s.db.QueryRow(`SELECT `+holdCols+` FROM holds WHERE ref=?`, ref))
}

// LatestHold returns the newest attempt of base ref; sql.ErrNoRows when there is none.
func (s *Store) LatestHold(base string) (Hold, error) {
	return scanHold(s.db.QueryRow(`SELECT `+holdCols+` FROM holds WHERE base_ref=? ORDER BY id DESC LIMIT 1`, base))
}

// CountHolds returns how many attempts base ref has.
func (s *Store) CountHolds(base string) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM holds WHERE base_ref=?`, base).Scan(&n)
	return n, err
}

// Reserve moves r.Amount from the buyer's wallet to the holds account. ErrInsufficient when the wallet does not
// cover it, ErrDuplicate when r.Ref was used before (nothing is reserved twice).
func (s *Store) Reserve(r HoldRequest) (Hold, error) {
	if r.Amount <= 0 {
		return Hold{}, errors.New("hold: amount must be positive")
	}
	if r.BaseRef == "" {
		r.BaseRef = r.Ref
	}
	if r.Uses <= 1 {
		r.Uses, r.Unit = 1, r.Amount
	}
	if r.Unit <= 0 || r.Unit*credits.Micro(r.Uses) != r.Amount {
		return Hold{}, errors.New("hold: amount must be unit × uses")
	}
	switch r.SizeClass {
	case "", credits.SizeS, credits.SizeM, credits.SizeL:
	default:
		return Hold{}, errors.New("hold: size class S, M or L")
	}
	if r.SizeClass != "" && r.Uses != 1 {
		return Hold{}, errors.New("hold: a credit hold covers one request")
	}
	now := time.Now().UnixMilli()
	err := s.ledgerTx(func(tx *sql.Tx) error {
		res, err := tx.Exec(`INSERT INTO holds(ref,base_ref,buyer_owner,key_id,key_name,model,source,amount,fee_bps,state,created_at,expires_at,
			seller_owner,node,listing_id,base_price,per_sec,uses,unit,size_class,price_version,node_key) VALUES(?,?,?,?,?,?,?,?,?,'held',?,?,?,?,?,?,?,?,?,?,?,?)`,
			r.Ref, r.BaseRef, r.Buyer, r.KeyID, r.KeyName, r.Model, r.Source, int64(r.Amount), r.FeeBps, now, r.ExpiresAt.UnixMilli(),
			r.Seller, r.Node, r.Listing, int64(r.BasePrice), int64(r.PerSec), r.Uses, int64(r.Unit), string(r.SizeClass), r.PriceVersion, r.NodeKey)
		if err != nil {
			if strings.Contains(err.Error(), "UNIQUE") {
				return ErrDuplicate
			}
			return err
		}
		id, _ := res.LastInsertId()
		if r.SizeClass != "" && r.EarnPolicy != nil && r.Seller != 0 && r.Seller != r.Buyer {
			if err := reserveEarnCheck(tx, id, r, *r.EarnPolicy, time.UnixMilli(now)); err != nil { // credits_ledger.go
				return err
			}
		}
		if err := enforceBudgets(tx, id, r, time.UnixMilli(now)); err != nil { // budget.go
			return err
		}
		w, err := accountID(tx, "wallet", r.Buyer)
		if err != nil {
			return err
		}
		h, err := accountID(tx, "holds", 0)
		if err != nil {
			return err
		}
		return post(tx, "reserve", "reserve:"+r.Ref, id, r.Model, now, []leg{{w, -int64(r.Amount)}, {h, int64(r.Amount)}})
	})
	if s.BudgetHook != nil && r.KeyID != 0 && (err == nil || errors.Is(err, ErrBudgetExceeded)) {
		s.BudgetHook(r.KeyID)
	}
	if err != nil {
		return Hold{}, err
	}
	return s.HoldByRef(r.Ref)
}

// Settlement says who served a held request and what it costs (capped at the hold).
type Settlement struct {
	Seller            int64
	Node              string
	Listing           int64
	BasePrice, PerSec credits.Micro
	Amount            credits.Micro
}

// Capture settles a held reservation: min(st.Amount, hold) is charged, the platform fee (fee_bps of it, rounded
// down) goes to the platform account, the rest to the seller's wallet, and whatever was reserved beyond the charge
// goes back to the buyer. A seller equal to the buyer is never charged (it is a refund). ErrNotHeld (with the
// hold as it is) when it was settled before, so a repeated capture never charges twice.
func (s *Store) Capture(ref string, st Settlement) (Hold, error) {
	now := time.Now().UnixMilli()
	err := s.ledgerTx(func(tx *sql.Tx) error {
		h, err := scanHold(tx.QueryRow(`SELECT `+holdCols+` FROM holds WHERE ref=?`, ref))
		if err != nil {
			return err
		}
		if h.State != HoldHeld {
			return ErrNotHeld
		}
		if h.SizeClass != "" {
			return errCreditHold
		}
		amount := min(max(st.Amount, 0), h.Remaining())
		if st.Seller == h.Buyer || st.Seller == 0 {
			amount = 0
		}
		fee := amount.MulDiv(h.FeeBps, 10000)
		hacc, err := accountID(tx, "holds", 0)
		if err != nil {
			return err
		}
		buyer, err := accountID(tx, "wallet", h.Buyer)
		if err != nil {
			return err
		}
		legs := []leg{{hacc, -int64(h.Remaining())}, {buyer, int64(h.Remaining() - amount)}}
		if amount > 0 {
			seller, err := accountID(tx, "wallet", st.Seller)
			if err != nil {
				return err
			}
			plat, err := accountID(tx, "platform", 0)
			if err != nil {
				return err
			}
			legs = append(legs, leg{seller, int64(amount - fee)}, leg{plat, int64(fee)})
		}
		state, kind := HoldCaptured, "capture"
		if amount == 0 {
			state, kind, fee = HoldRefunded, "refund", 0
		}
		txID, err := postTx(tx, kind, kind+":"+ref, h.ID, h.Model, now, legs)
		if err != nil {
			return err
		}
		if err := legacyEntries(tx, "settle:"+ref, h, st.Seller, amount, fee, txID, now); err != nil {
			return err
		}
		charged := 0
		if amount > 0 {
			charged = 1
		}
		_, err = tx.Exec(`UPDATE holds SET state=?, settled_at=?, seller_owner=?, node=?, listing_id=?, base_price=?, per_sec=?, captured=captured+?,
			fee=fee+?, consumed=consumed+1, charged_uses=charged_uses+? WHERE id=? AND state='held'`, state, now, st.Seller, st.Node, st.Listing,
			int64(st.BasePrice), int64(st.PerSec), int64(amount), int64(fee), charged, h.ID)
		return err
	})
	h, herr := s.HoldByRef(ref)
	if err != nil {
		return h, err
	}
	return h, herr
}

// CaptureUse settles use seq (1 … uses) of a multi-use hold (a direct ticket): min(amount, unit, remaining) is
// charged with the fee split as in Capture (0 for a failed use, which only counts the use; an unverified use, one
// without a valid buyer receipt, is never charged and counted apart). Each (ref, seq) settles
// once (ErrDuplicate after that, nothing charged); seq beyond the hold's uses is refused. When every use has been
// reported the unused remainder goes back to the buyer and the hold closes.
func (s *Store) CaptureUse(ref string, seq int, amount credits.Micro, verified bool) (Hold, error) {
	now := time.Now().UnixMilli()
	err := s.ledgerTx(func(tx *sql.Tx) error {
		h, err := scanHold(tx.QueryRow(`SELECT `+holdCols+` FROM holds WHERE ref=?`, ref))
		if err != nil {
			return err
		}
		if seq < 1 || seq > h.Uses {
			return fmt.Errorf("hold: use %d of %d", seq, h.Uses)
		}
		if h.State != HoldHeld {
			return ErrNotHeld
		}
		if h.SizeClass != "" {
			return errCreditHold
		}
		amount = min(max(amount, 0), h.Unit, h.Remaining())
		if h.Seller == h.Buyer || h.Seller == 0 || !verified {
			amount = 0
		}
		unverified := 0
		if !verified {
			unverified = 1
		}
		fee := amount.MulDiv(h.FeeBps, 10000)
		hacc, err := accountID(tx, "holds", 0)
		if err != nil {
			return err
		}
		var legs []leg
		if amount > 0 {
			seller, err := accountID(tx, "wallet", h.Seller)
			if err != nil {
				return err
			}
			plat, err := accountID(tx, "platform", 0)
			if err != nil {
				return err
			}
			legs = []leg{{hacc, -int64(amount)}, {seller, int64(amount - fee)}, {plat, int64(fee)}}
		}
		txID, err := postTx(tx, "capture", fmt.Sprintf("use:%s#%d", ref, seq), h.ID, h.Model, now, legs)
		if err != nil {
			return err
		}
		if err := legacyEntries(tx, fmt.Sprintf("use:%s#%d", ref, seq), h, h.Seller, amount, fee, txID, now); err != nil {
			return err
		}
		charged := 0
		if amount > 0 {
			charged = 1
		}
		if _, err := tx.Exec(`UPDATE holds SET captured=captured+?, fee=fee+?, consumed=consumed+1, charged_uses=charged_uses+?, unverified=unverified+?
			WHERE id=?`, int64(amount), int64(fee), charged, unverified, h.ID); err != nil {
			return err
		}
		if h.Consumed+1 < h.Uses {
			return nil
		}
		left := h.Remaining() - amount
		buyer, err := accountID(tx, "wallet", h.Buyer)
		if err != nil {
			return err
		}
		if err := post(tx, "refund", "refund:"+ref, h.ID, "unused", now, []leg{{hacc, -int64(left)}, {buyer, int64(left)}}); err != nil {
			return err
		}
		state := HoldRefunded
		if h.Captured+amount > 0 {
			state = HoldCaptured
		}
		_, err = tx.Exec(`UPDATE holds SET state=?, settled_at=? WHERE id=?`, state, now, h.ID)
		return err
	})
	h, herr := s.HoldByRef(ref)
	if err != nil {
		return h, err
	}
	return h, herr
}

// Refund returns what is still reserved to the buyer and closes the hold. ErrNotHeld when it was settled before.
func (s *Store) Refund(ref, memo string) (Hold, error) {
	now := time.Now().UnixMilli()
	err := s.ledgerTx(func(tx *sql.Tx) error {
		h, err := scanHold(tx.QueryRow(`SELECT `+holdCols+` FROM holds WHERE ref=?`, ref))
		if err != nil {
			return err
		}
		if h.State != HoldHeld {
			return ErrNotHeld
		}
		if h.SizeClass != "" { // a credit hold: the one release path, exactly one credits.released
			reason := credits.ReleaseNotServed
			if memo == "expired" {
				reason = credits.ReleaseExpired
			}
			_, err := releaseTx(tx, h, reason, time.UnixMilli(now))
			return err
		}
		hacc, err := accountID(tx, "holds", 0)
		if err != nil {
			return err
		}
		buyer, err := accountID(tx, "wallet", h.Buyer)
		if err != nil {
			return err
		}
		if memo == "" {
			memo = h.Model
		}
		if err := post(tx, "refund", "refund:"+ref, h.ID, memo, now, []leg{{hacc, -int64(h.Remaining())}, {buyer, int64(h.Remaining())}}); err != nil {
			return err
		}
		state := HoldRefunded
		if h.Captured > 0 {
			state = HoldCaptured // partly used multi-use ticket: the rest came back
		}
		_, err = tx.Exec(`UPDATE holds SET state=?, settled_at=? WHERE id=? AND state='held'`, state, now, h.ID)
		return err
	})
	h, herr := s.HoldByRef(ref)
	if err != nil {
		return h, err
	}
	return h, herr
}

// ExpireHolds refunds every hold still held after its expiry and returns how many. Direct holds created before
// directCutoff are refunded too, whatever their recorded expiry (holds reserved under an older, longer grace);
// a zero directCutoff disables that.
func (s *Store) ExpireHolds(now, directCutoff time.Time) (int, error) {
	cut := int64(0)
	if !directCutoff.IsZero() {
		cut = directCutoff.UnixMilli()
	}
	rows, err := s.db.Query(`SELECT ref FROM holds WHERE state='held' AND (expires_at<? OR (source='direct' AND created_at<?)) LIMIT 10000`,
		now.UnixMilli(), cut)
	if err != nil {
		return 0, err
	}
	var refs []string
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			rows.Close()
			return 0, err
		}
		refs = append(refs, r)
	}
	rows.Close()
	n := 0
	for _, r := range refs {
		if _, err := s.Refund(r, "expired"); err == nil {
			n++
		} else if !errors.Is(err, ErrNotHeld) {
			return n, err
		}
	}
	return n, nil
}

// CaptureLateUse settles use seq of a direct hold that was already closed (its unused rest went back to the
// buyer at expiry + grace) when the node reports it late. The use is counted on the hold; a verified use with an
// amount > 0 is charged afresh from the buyer's wallet (min(amount, unit), fee split as in CaptureUse) if the
// wallet covers it, otherwise it is recorded uncharged and ErrInsufficient is returned. Each (ref, seq) settles
// once (ErrDuplicate). It returns what was charged.
func (s *Store) CaptureLateUse(ref string, seq int, amount credits.Micro, verified bool) (credits.Micro, error) {
	now := time.Now().UnixMilli()
	var charged credits.Micro
	settle := func(charge bool) error {
		return s.ledgerTx(func(tx *sql.Tx) error {
			h, err := scanHold(tx.QueryRow(`SELECT `+holdCols+` FROM holds WHERE ref=?`, ref))
			if err != nil {
				return err
			}
			if seq < 1 || seq > h.Uses {
				return fmt.Errorf("hold: use %d of %d", seq, h.Uses)
			}
			if h.State == HoldHeld {
				return errors.New("hold: still open")
			}
			if h.SizeClass != "" {
				return errCreditHold
			}
			amt := min(max(amount, 0), h.Unit)
			if !charge || !verified || h.Seller == h.Buyer || h.Seller == 0 {
				amt = 0
			}
			fee := amt.MulDiv(h.FeeBps, 10000)
			var legs []leg
			if amt > 0 {
				if err := lateUseWithinBudget(tx, h, amt, time.UnixMilli(now)); err != nil { // budget.go
					return err
				}
				buyer, err := accountID(tx, "wallet", h.Buyer)
				if err != nil {
					return err
				}
				seller, err := accountID(tx, "wallet", h.Seller)
				if err != nil {
					return err
				}
				plat, err := accountID(tx, "platform", 0)
				if err != nil {
					return err
				}
				legs = []leg{{buyer, -int64(amt)}, {seller, int64(amt - fee)}, {plat, int64(fee)}}
			}
			txID, err := postTx(tx, "capture", fmt.Sprintf("use:%s#%d", ref, seq), h.ID, h.Model+" (late)", now, legs)
			if err != nil {
				return err
			}
			if err := legacyEntries(tx, fmt.Sprintf("late:%s#%d", ref, seq), h, h.Seller, amt, fee, txID, now); err != nil {
				return err
			}
			c, u := 0, 0
			if amt > 0 {
				c = 1
			}
			if !verified {
				u = 1
			}
			state := h.State
			if amt > 0 {
				state = HoldCaptured
			}
			_, err = tx.Exec(`UPDATE holds SET state=?, captured=captured+?, fee=fee+?, consumed=consumed+1, charged_uses=charged_uses+?, unverified=unverified+?
				WHERE id=?`, state, int64(amt), int64(fee), c, u, h.ID)
			charged = amt
			return err
		})
	}
	err := settle(true)
	if errors.Is(err, ErrInsufficient) || errors.Is(err, ErrBudgetExceeded) {
		if err2 := settle(false); err2 != nil {
			return 0, err2
		}
		return 0, err
	}
	return charged, err
}

// Balance returns an owner's wallet balance.
func (s *Store) Balance(owner int64) (credits.Micro, error) {
	var b int64
	err := s.db.QueryRow(`SELECT balance FROM ledger_accounts WHERE kind='wallet' AND owner_id=?`, owner).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return credits.Micro(b), err
}

// PlatformBalance returns the fees collected.
func (s *Store) PlatformBalance() (credits.Micro, error) {
	var b int64
	err := s.db.QueryRow(`SELECT balance FROM ledger_accounts WHERE kind='platform'`).Scan(&b)
	return credits.Micro(b), err
}

// WalletEntry is one movement of a wallet.
type WalletEntry struct {
	ID     int64         `json:"id"`
	Time   time.Time     `json:"at"`
	Kind   string        `json:"kind"` // grant, reserve, capture, refund
	Amount credits.Micro `json:"amount"`
	Memo   string        `json:"memo"`
	Ref    string        `json:"ref"`
}

// WalletHistory returns an owner's wallet entries, newest first.
func (s *Store) WalletHistory(owner int64, limit int) ([]WalletEntry, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	rows, err := s.db.Query(`SELECT e.id, e.created_at, t.kind, e.amount, t.memo, t.ref FROM ledger_entries e
		JOIN ledger_tx t ON t.id=e.tx_id JOIN ledger_accounts a ON a.id=e.account_id
		WHERE a.kind='wallet' AND a.owner_id=? ORDER BY e.id DESC LIMIT ?`, owner, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WalletEntry{}
	for rows.Next() {
		var w WalletEntry
		var at, amt int64
		if err := rows.Scan(&w.ID, &at, &w.Kind, &amt, &w.Memo, &w.Ref); err != nil {
			return nil, err
		}
		w.Time, w.Amount = time.UnixMilli(at).UTC(), credits.Micro(amt)
		out = append(out, w)
	}
	return out, rows.Err()
}

// OpenHolds returns a buyer's holds that are not settled yet, newest first.
func (s *Store) OpenHolds(owner int64, limit int) ([]Hold, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	rows, err := s.db.Query(`SELECT `+holdCols+` FROM holds WHERE buyer_owner=? AND state='held' ORDER BY id DESC LIMIT ?`, owner, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Hold{}
	for rows.Next() {
		h, err := scanHold(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// EarningRow is what an owner earned on one day for one node and model.
type EarningRow struct {
	Day      string        `json:"day"`
	Node     string        `json:"node"`
	Model    string        `json:"model"`
	Requests int64         `json:"requests"`
	Gross    credits.Micro `json:"gross"`
	Fee      credits.Micro `json:"fee"`
	Net      credits.Micro `json:"net"`
	// Unverified: uses the node reported without a valid buyer receipt; not paid.
	Unverified int64 `json:"unverified"`
}

// Earnings returns an owner's captured sales since (UTC days), newest day first.
func (s *Store) Earnings(owner int64, since time.Time) ([]EarningRow, error) {
	rows, err := s.db.Query(`SELECT strftime('%Y-%m-%d', created_at/1000, 'unixepoch') d, node, model, SUM(charged_uses), SUM(captured), SUM(fee),
		SUM(unverified) FROM holds WHERE seller_owner=? AND (captured>0 OR unverified>0) AND created_at>=? GROUP BY d, node, model ORDER BY d DESC, node, model`,
		owner, since.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []EarningRow{}
	for rows.Next() {
		var e EarningRow
		var g, f int64
		if err := rows.Scan(&e.Day, &e.Node, &e.Model, &e.Requests, &g, &f, &e.Unverified); err != nil {
			return nil, err
		}
		e.Gross, e.Fee, e.Net = credits.Micro(g), credits.Micro(f), credits.Micro(g-f)
		out = append(out, e)
	}
	return out, rows.Err()
}

// SpendRow is what an owner's key spent on one day for one model.
type SpendRow struct {
	Day      string        `json:"day"`
	Key      string        `json:"key"`
	Model    string        `json:"model"`
	Requests int64         `json:"requests"`
	Spent    credits.Micro `json:"spent"`
}

// Spend returns an owner's captured purchases since, newest day first.
func (s *Store) Spend(owner int64, since time.Time) ([]SpendRow, error) {
	rows, err := s.db.Query(`SELECT strftime('%Y-%m-%d', created_at/1000, 'unixepoch') d, key_name, model, SUM(charged_uses), SUM(captured)
		FROM holds WHERE buyer_owner=? AND captured>0 AND created_at>=? GROUP BY d, key_name, model ORDER BY d DESC, key_name, model`,
		owner, since.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SpendRow{}
	for rows.Next() {
		var e SpendRow
		var sp int64
		if err := rows.Scan(&e.Day, &e.Key, &e.Model, &e.Requests, &sp); err != nil {
			return nil, err
		}
		e.Spent = credits.Micro(sp)
		out = append(out, e)
	}
	return out, rows.Err()
}

// LedgerCheck verifies the ledger's invariants: every transaction sums to zero, every account balance equals the
// sum of its entries, no account but issuance is negative, and the holds account equals the open holds.
func (s *Store) LedgerCheck() error {
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM (SELECT tx_id FROM ledger_entries GROUP BY tx_id HAVING SUM(amount)<>0)`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("ledger: %d unbalanced transactions", n)
	}
	var total int64
	if err := s.db.QueryRow(`SELECT COALESCE(SUM(amount),0) FROM ledger_entries`).Scan(&total); err != nil {
		return err
	}
	if total != 0 {
		return fmt.Errorf("ledger: entries sum to %d", total)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM ledger_accounts a WHERE a.balance <> COALESCE((SELECT SUM(amount) FROM ledger_entries e WHERE e.account_id=a.id),0)`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("ledger: %d account balances differ from their entries", n)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM ledger_accounts WHERE kind<>'issuance' AND balance<0`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("ledger: %d negative balances", n)
	}
	var holds, open int64
	if err := s.db.QueryRow(`SELECT balance FROM ledger_accounts WHERE kind='holds'`).Scan(&holds); err != nil {
		return err
	}
	if err := s.db.QueryRow(`SELECT COALESCE(SUM(amount-captured),0) FROM holds WHERE state='held'`).Scan(&open); err != nil {
		return err
	}
	if holds != open {
		return fmt.Errorf("ledger: holds account %d, open holds %d", holds, open)
	}
	return nil
}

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
