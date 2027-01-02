// SPDX-License-Identifier: Apache-2.0

package store

import (
	"cmp"
	"database/sql"
	"errors"
	"slices"
	"sync"
	"time"

	"kinherd.dev/hub/server/internal/credits"
)

// A listing is an owner's terms for one model on one of its nodes: on or off, for whom, at what price.
const listingSchema = `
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
`

// Listing visibilities.
const (
	VisibilityPrivate = "private" // only the owner's own keys
	VisibilityMarket  = "market"  // any owner's client keys
)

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
	return scanListings(rows)
}

func scanListings(rows *sql.Rows) ([]Listing, error) {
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

// listingCache holds every listing by model: routing needs them for each request and they seldom change. Whoever writes
// the table calls drop after the commit (ChangeListing, StopOffering and DeleteAccount; one process has the database open).
type listingCache struct {
	mu      sync.Mutex // also held while the table is read, so a slow read cannot bring back what drop removed
	byModel map[string][]Listing
}

func (c *listingCache) drop() {
	c.mu.Lock()
	c.byModel = nil
	c.mu.Unlock()
}

// ListingsForModel returns every listing of model id, from memory. The slice is shared: callers do not change it.
func (s *Store) ListingsForModel(model string) ([]Listing, error) {
	c := &s.listCache
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.byModel == nil {
		all, err := s.AllListings()
		if err != nil {
			return nil, err
		}
		c.byModel = map[string][]Listing{}
		for _, l := range all {
			c.byModel[l.Model] = append(c.byModel[l.Model], l)
		}
	}
	return c.byModel[model], nil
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
	return s.ChangeListing(l.Owner, l.Node, l.Model, func(cur *Listing) error {
		*cur = l
		return nil
	})
}

// ChangeListing changes owner's listing of model on node in one transaction: change gets it as it is now, or a new one
// (private, on), so what another change stored a moment before stays. Nothing is stored when change fails, and its error
// is returned as it is. It must not use the store: the transaction holds the write lock.
func (s *Store) ChangeListing(owner int64, node, model string, change func(*Listing) error) (Listing, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return Listing{}, err
	}
	defer tx.Rollback() //nolint:errcheck
	l, err := scanListing(tx.QueryRow(oneListing, node, model))
	if errors.Is(err, sql.ErrNoRows) || err == nil && l.Owner != owner { // a former owner's terms are void
		l, err = Listing{Owner: owner, Node: node, Model: model, Enabled: true, Visibility: VisibilityPrivate}, nil
	}
	if err != nil {
		return Listing{}, err
	}
	if err := change(&l); err != nil {
		return Listing{}, err
	}
	if l.Visibility != VisibilityPrivate && l.Visibility != VisibilityMarket {
		return l, errors.New(`visibility: "private" or "market"`)
	}
	if l.Price < 0 || l.PerSecond < 0 || l.Price > credits.Max || l.PerSecond > credits.Max {
		return l, errors.New("price: 0 or more credits")
	}
	if _, err := tx.Exec(`INSERT INTO listings(owner_id,node,model,price,price_per_sec,enabled,visibility,updated_at) VALUES(?,?,?,?,?,?,?,?)
		ON CONFLICT(node,model) DO UPDATE SET owner_id=excluded.owner_id, price=excluded.price, price_per_sec=excluded.price_per_sec,
		enabled=excluded.enabled, visibility=excluded.visibility, updated_at=excluded.updated_at`,
		owner, node, model, int64(l.Price), int64(l.PerSecond), boolInt(l.Enabled), l.Visibility, time.Now().UnixMilli()); err != nil {
		return l, err
	}
	if l, err = scanListing(tx.QueryRow(oneListing, node, model)); err != nil {
		return l, err
	}
	err = tx.Commit()
	s.listCache.drop()
	return l, err
}

// StopOffering makes every listing of owner that is on the market private, the paused ones too, in one step at now, and
// returns them. Prices stay.
func (s *Store) StopOffering(owner int64, now time.Time) ([]Listing, error) {
	rows, err := s.db.Query(`UPDATE listings SET visibility='private', updated_at=? WHERE owner_id=? AND visibility='market' RETURNING `+listingCols,
		now.UnixMilli(), owner)
	if err != nil {
		return nil, err
	}
	defer s.listCache.drop()
	out, err := scanListings(rows)
	slices.SortFunc(out, func(a, b Listing) int { return cmp.Or(cmp.Compare(a.Node, b.Node), cmp.Compare(a.Model, b.Model)) })
	return out, err
}

const oneListing = `SELECT ` + listingCols + ` FROM listings WHERE node=? AND model=?`
