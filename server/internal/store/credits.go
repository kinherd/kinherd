// SPDX-License-Identifier: Apache-2.0

package store

import (
	"errors"
	"time"

	"kinherd.dev/hub/server/internal/credits"
)

// The credits ledger (docs/CREDITS.md). credit_entries is append-only and records every movement of credits in
// the shape owners, the operator and the event feed see (spend, earn, fee, grant, adjustment), written in the same
// transaction as the double-entry ledger_tx it describes. Pending earnings are lots beside the entries, a node's
// or owner's earnings can be frozen, and canary probe results are kept for review.

const creditsSchema = `
CREATE TABLE IF NOT EXISTS credit_entries (
  id            INTEGER PRIMARY KEY,
  ref           TEXT NOT NULL UNIQUE,
  kind          TEXT NOT NULL CHECK (kind IN ('spend','earn','fee','grant','adjustment','expiry')),
  owner_id      INTEGER NOT NULL,
  amount        INTEGER NOT NULL CHECK (amount <> 0),
  counterparty  INTEGER NOT NULL DEFAULT 0,
  model         TEXT NOT NULL DEFAULT '',
  size_class    TEXT NOT NULL DEFAULT '' CHECK (size_class IN ('','S','M','L')),
  node_key      INTEGER NOT NULL DEFAULT 0,
  hold_id       INTEGER NOT NULL DEFAULT 0,
  price_version TEXT NOT NULL DEFAULT '',
  tx_id         INTEGER NOT NULL DEFAULT 0,
  tag           TEXT NOT NULL DEFAULT '',
  memo          TEXT NOT NULL DEFAULT '',
  reason        TEXT NOT NULL DEFAULT '',
  actor         TEXT NOT NULL DEFAULT '',
  reverses      INTEGER NOT NULL DEFAULT 0,
  created_at    INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS credit_entries_owner ON credit_entries(owner_id, id);
CREATE INDEX IF NOT EXISTS credit_entries_hold ON credit_entries(hold_id);
CREATE INDEX IF NOT EXISTS credit_entries_kind ON credit_entries(kind, owner_id, created_at);

CREATE TABLE IF NOT EXISTS credit_pending (
  entry_id   INTEGER PRIMARY KEY REFERENCES credit_entries(id),
  owner_id   INTEGER NOT NULL,
  node_key   INTEGER NOT NULL DEFAULT 0,
  amount     INTEGER NOT NULL CHECK (amount > 0),
  release_at INTEGER NOT NULL,
  state      TEXT NOT NULL CHECK (state IN ('pending','frozen','available','reversed')),
  freeze_id  INTEGER NOT NULL DEFAULT 0,
  done_at    INTEGER
);
CREATE INDEX IF NOT EXISTS credit_pending_due ON credit_pending(state, release_at);
CREATE INDEX IF NOT EXISTS credit_pending_owner ON credit_pending(owner_id, state);

CREATE TABLE IF NOT EXISTS credit_earn_daily (
  day      TEXT NOT NULL,
  seller   INTEGER NOT NULL,
  buyer    INTEGER NOT NULL,
  earned   INTEGER NOT NULL DEFAULT 0,
  requests INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (day, seller, buyer)
);

CREATE TABLE IF NOT EXISTS credit_freezes (
  id         INTEGER PRIMARY KEY,
  ref        TEXT NOT NULL UNIQUE,
  owner_id   INTEGER NOT NULL,
  node_key   INTEGER NOT NULL DEFAULT 0,
  reason     TEXT NOT NULL,
  actor      TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  lifted_at  INTEGER,
  lifted_by  TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS credit_freezes_owner ON credit_freezes(owner_id) WHERE lifted_at IS NULL;

CREATE TABLE IF NOT EXISTS credit_canary (
  id         INTEGER PRIMARY KEY,
  ref        TEXT NOT NULL UNIQUE,
  node_key   INTEGER NOT NULL,
  owner_id   INTEGER NOT NULL,
  model      TEXT NOT NULL,
  ok         INTEGER NOT NULL,
  latency_ms REAL NOT NULL DEFAULT 0,
  reason     TEXT NOT NULL DEFAULT '',
  freeze_id  INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS credit_canary_node ON credit_canary(node_key, id);
`

// ErrNotBuilt is what the credits ledger's methods answer until they are implemented.
var ErrNotBuilt = errors.New("credits: not implemented yet")

// Errors of the credits ledger (besides ErrInsufficient, ErrDuplicate, ErrNotHeld and ErrBudgetExceeded).
var (
	ErrNotReversible = errors.New("credits: only a pending or frozen earn can be reversed")
	ErrFrozen        = errors.New("credits: earnings frozen")
)

// CreditEntry is one row of credit_entries. Counterparty is for the operator only: owner-facing answers leave
// it out.
type CreditEntry struct {
	ID           int64             `json:"id"`
	Ref          string            `json:"ref"`
	Kind         string            `json:"kind"`
	Owner        int64             `json:"owner"`
	Amount       credits.Micro     `json:"amount"`
	Counterparty int64             `json:"counterparty,omitempty"`
	Model        string            `json:"model,omitempty"`
	SizeClass    credits.SizeClass `json:"sizeClass,omitempty"`
	NodeKey      int64             `json:"nodeKey,omitempty"`
	Node         string            `json:"node,omitempty"` // the node key's name (earn entries)
	HoldID       int64             `json:"holdId,omitempty"`
	PriceVersion string            `json:"priceVersion,omitempty"`
	Tag          string            `json:"tag,omitempty"`
	Memo         string            `json:"memo,omitempty"`
	Reason       string            `json:"reason,omitempty"`
	Actor        string            `json:"actor,omitempty"`
	Reverses     int64             `json:"reverses,omitempty"`
	CreatedAt    time.Time         `json:"at"`
	// Earn entries: the pending lot's state and when it becomes (or became) available.
	LotState    string     `json:"state,omitempty"`
	AvailableAt *time.Time `json:"availableAt,omitempty"`
}

// CreditSummary is an owner's balance.
type CreditSummary struct {
	Owner           int64         `json:"owner"`
	Available       credits.Micro `json:"available"` // spendable now (the wallet; open holds already taken out)
	Held            credits.Micro `json:"held"`      // open holds
	Pending         credits.Micro `json:"pending"`   // earned, not spendable yet
	Frozen          credits.Micro `json:"frozen"`    // pending lots under a freeze
	NextAvailableAt *time.Time    `json:"nextAvailableAt"`
	EarnedToday     credits.Micro `json:"earnedToday"` // UTC day
	EarnCap         credits.Micro `json:"earnCap"`     // 0 = no cap
}

// CreditBalance is one owner's balance for reconciliation.
type CreditBalance struct {
	Owner     int64         `json:"owner"`
	Available credits.Micro `json:"available"`
	Held      credits.Micro `json:"held"`
	Pending   credits.Micro `json:"pending"`
	Frozen    credits.Micro `json:"frozen"`
	Entries   credits.Micro `json:"entries"` // the sum of the owner's credit_entries (= available + held + pending + frozen)
}

// CreditSpendDay is an owner's spend per UTC day and model.
type CreditSpendDay struct {
	Day      string        `json:"day"`
	Model    string        `json:"model"`
	Requests int64         `json:"requests"`
	Spent    credits.Micro `json:"spent"`
}

// CreditEarnDay is an owner's earnings per UTC day, node and model.
type CreditEarnDay struct {
	Day      string        `json:"day"`
	Node     string        `json:"node"`
	Model    string        `json:"model"`
	Requests int64         `json:"requests"`
	Earned   credits.Micro `json:"earned"`
	Fee      credits.Micro `json:"fee"`
}

// CreditDaily is an owner's spend and earnings per day.
type CreditDaily struct {
	Spend []CreditSpendDay `json:"spend"`
	Earn  []CreditEarnDay  `json:"earn"`
}

// CreditSettlement is what the server knows when a credit hold's request came back with a result.
type CreditSettlement struct {
	Seller      int64 // the serving node's owner
	NodeKey     int64 // the serving node's key id
	Node        string
	Listing     int64
	Price       credits.Micro // the table price; capped at the hold's remaining amount
	SameNetwork bool          // buyer and node share a client network: released, nothing earned
	SellerSince time.Time     // the seller account's creation (for the young-account pending window)
}

// SettleResult is the outcome of SettleHold.
type SettleResult struct {
	Hold     Hold
	Settled  bool          // false: released (Reason says why)
	Reason   string        // credits.Release* when released
	Price    credits.Micro // charged to the buyer
	Earn     credits.Micro
	Fee      credits.Micro
	Entries  []CreditEntry
	Pending  *time.Time // when the earn becomes available (nil: at once)
	EventIDs []string   // events written in the same transaction
}

// CreditGrant is an operator's or the hub's grant.
type CreditGrant struct {
	Owner  int64
	Amount credits.Micro // more than 0
	Ref    string        // idempotency key (credits.WelcomeRef for the welcome grant, console:<op>:<uuid> for operators)
	Tag    string        // credits.Tag*
	Memo   string
	Actor  string
}

// CreditAdjustment is a signed operator correction of one owner's available balance, against issuance.
type CreditAdjustment struct {
	Owner  int64
	Amount credits.Micro // not 0; negative takes credits away (never below 0 available: ErrInsufficient)
	Ref    string
	Reason string
	Actor  string
}

// CreditReversal reverses a settlement whose earn entry is still pending or frozen: the seller loses the earn,
// the platform the fee, and the buyer gets the price back, as three adjustment entries.
type CreditReversal struct {
	Entry  int64 // the earn entry
	Ref    string
	Reason string
	Actor  string
}

// CreditFreeze freezes an owner's earnings, or one node's: the pending lots stop maturing and the node (or every
// node of the owner) is not offered to other owners until the freeze is lifted.
type CreditFreeze struct {
	Owner   int64
	NodeKey int64 // 0 = every node of the owner
	Ref     string
	Reason  string
	Actor   string
}

// CreditFreezeRow is a stored freeze.
type CreditFreezeRow struct {
	ID        int64      `json:"id"`
	Ref       string     `json:"ref"`
	Owner     int64      `json:"owner"`
	NodeKey   int64      `json:"nodeKey,omitempty"`
	Node      string     `json:"node,omitempty"`
	Reason    string     `json:"reason"`
	Actor     string     `json:"actor"`
	CreatedAt time.Time  `json:"createdAt"`
	LiftedAt  *time.Time `json:"liftedAt,omitempty"`
	LiftedBy  string     `json:"liftedBy,omitempty"`
}

// CanaryResult is one canary probe's outcome, as the prober reports it.
type CanaryResult struct {
	NodeKey   int64
	Model     string
	OK        bool
	LatencyMS float64
	Reason    string
	Ref       string
	Actor     string
}

// CanaryRow is a stored canary result.
type CanaryRow struct {
	ID        int64     `json:"id"`
	Ref       string    `json:"ref"`
	NodeKey   int64     `json:"nodeKey"`
	Node      string    `json:"node"`
	Owner     int64     `json:"owner"`
	Model     string    `json:"model"`
	OK        bool      `json:"ok"`
	LatencyMS float64   `json:"latencyMs"`
	Reason    string    `json:"reason,omitempty"`
	Freeze    int64     `json:"freeze,omitempty"`
	CreatedAt time.Time `json:"at"`
}

// --- the ledger (stubs until implemented) ---

// SettleHold settles a credit hold: spend on the buyer, earn on the seller (pending under pol), fee on the
// platform, and credits.settled, in one transaction. A hold the caps, a shared network or a freeze rule out is
// released instead (credits.released). A second call for the same ref answers ErrNotHeld.
func (s *Store) SettleHold(ref string, st CreditSettlement, pol credits.EarnPolicy, now time.Time) (SettleResult, error) {
	return SettleResult{}, ErrNotBuilt
}

// ReleaseHold gives a credit hold back to the buyer in full and records credits.released. ErrNotHeld when it was
// settled or released already.
func (s *Store) ReleaseHold(ref, reason string, now time.Time) (Hold, error) {
	return Hold{}, ErrNotBuilt
}

// CanEarn reports whether seller may earn amount more from buyer today under pol, and if not which
// credits.Release* reason applies (earn_cap or frozen).
func (s *Store) CanEarn(seller, buyer, nodeKey int64, amount credits.Micro, pol credits.EarnPolicy, now time.Time) (bool, string, error) {
	return true, "", nil
}

// Frozen reports whether the owner's earnings, or the node's, are under a freeze.
func (s *Store) Frozen(owner, nodeKey int64) (bool, error) { return false, nil }

// CreditSummary is owner's balance at now.
func (s *Store) CreditSummary(owner int64, pol credits.EarnPolicy, now time.Time) (CreditSummary, error) {
	return CreditSummary{Owner: owner}, ErrNotBuilt
}

// CreditEntries are owner's entries, newest first, with ids below before (0 = from the newest).
func (s *Store) CreditEntries(owner, before int64, limit int) ([]CreditEntry, error) {
	return nil, ErrNotBuilt
}

// CreditDaily is owner's spend and earnings per UTC day since since.
func (s *Store) CreditDaily(owner int64, since time.Time) (CreditDaily, error) {
	return CreditDaily{}, ErrNotBuilt
}

// GrantCredits records a grant; the bool is true when ref was applied before (nothing changed).
func (s *Store) GrantCredits(g CreditGrant, now time.Time) (CreditEntry, bool, error) {
	return CreditEntry{}, false, ErrNotBuilt
}

// AdjustCredits records an operator adjustment.
func (s *Store) AdjustCredits(a CreditAdjustment, now time.Time) ([]CreditEntry, bool, error) {
	return nil, false, ErrNotBuilt
}

// ReverseEarn reverses a pending or frozen earn (ErrNotReversible otherwise).
func (s *Store) ReverseEarn(r CreditReversal, now time.Time) ([]CreditEntry, bool, error) {
	return nil, false, ErrNotBuilt
}

// FreezeCredits places a freeze and freezes the matching pending lots.
func (s *Store) FreezeCredits(f CreditFreeze, now time.Time) (CreditFreezeRow, bool, error) {
	return CreditFreezeRow{}, false, ErrNotBuilt
}

// LiftFreeze lifts freeze id; its lots go back to pending (and mature on the next sweep when due).
func (s *Store) LiftFreeze(id int64, actor string, now time.Time) (CreditFreezeRow, error) {
	return CreditFreezeRow{}, ErrNotBuilt
}

// CreditFreezes lists freezes, the active ones only when active.
func (s *Store) CreditFreezes(active bool, limit int) ([]CreditFreezeRow, error) {
	return nil, ErrNotBuilt
}

// RecordCanary stores a canary result; a failed one freezes the node (FreezeCredits, actor "canary").
func (s *Store) RecordCanary(c CanaryResult, now time.Time) (CanaryRow, bool, error) {
	return CanaryRow{}, false, ErrNotBuilt
}

// CanaryResults are the newest canary results.
func (s *Store) CanaryResults(limit int) ([]CanaryRow, error) { return nil, ErrNotBuilt }

// MaturePending makes pending lots due at now available (pending → wallet), at most limit per call, and records
// credits.available for each. It returns how many.
func (s *Store) MaturePending(now time.Time, limit int) (int, error) { return 0, nil }

// CreditEntriesAfter is the operator's feed of entries with ids above after (owner AllOwners = every owner).
func (s *Store) CreditEntriesAfter(after int64, limit int, owner int64) ([]CreditEntry, error) {
	return nil, ErrNotBuilt
}

// CreditBalances are owners' balances with owner ids above after, in id order.
func (s *Store) CreditBalances(after int64, limit int) ([]CreditBalance, error) {
	return nil, ErrNotBuilt
}

// CreditCheck verifies the credits ledger against the double-entry ledger (LedgerCheck plus: every owner's
// entries sum to available + held + pending + frozen, fees to the platform account, open lots to the pending
// accounts).
func (s *Store) CreditCheck() error { return nil }
