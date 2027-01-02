// SPDX-License-Identifier: Apache-2.0

package credits

import "time"

// Event types of the credits ledger on the hub's event outbox, signed webhook and pull feed (docs/CREDITS.md,
// "Events"). Ids are derived (store.DerivedEventID) from the type and the hold ref, entry ref or freeze ref, so a
// re-send has the same id. Payloads carry ids, owners, models, size classes and amounts only: never content, byte
// counts, client addresses or key names.
const (
	EventSettled   = "credits.settled"   // a hold settled: spend, earn and fee entries
	EventReleased  = "credits.released"  // a hold was released in full (no entries)
	EventGranted   = "credits.granted"   // a grant entry
	EventAdjusted  = "credits.adjusted"  // adjustment entries (an operator correction or a reversal)
	EventAvailable = "credits.available" // a pending earn became spendable
	EventFrozen    = "credits.frozen"    // a node's or an account's earnings were frozen
	EventUnfrozen  = "credits.unfrozen"  // a freeze was lifted
	EventCanary    = "credits.canary"    // a canary probe result was recorded
	EventPrices    = "credits.prices"    // a price table was stored
	EventReported  = "credits.reported"  // a person reported a use
	EventExpired   = "credits.expired"   // reserved: grant lots do not expire yet
)

// EntryJSON is one ledger entry inside an event.
type EntryJSON struct {
	ID      int64  `json:"id"`
	Kind    string `json:"kind"`
	Owner   int64  `json:"owner"` // PlatformOwner (0) for fees
	Amount  Micro  `json:"amount"`
	Pending bool   `json:"pending,omitempty"` // an earn that is not spendable yet
}

// SettledData is the data of credits.settled (event owner: the buyer).
type SettledData struct {
	Hold         string      `json:"hold"`   // the hold's ref, the settlement's idempotency key
	HoldID       int64       `json:"holdId"` // the hold's id on this hub
	Source       string      `json:"source"` // relay | direct
	Model        string      `json:"model"`
	SizeClass    SizeClass   `json:"sizeClass"`
	PriceVersion string      `json:"priceVersion"` // "" when the hub prices from listings
	Price        Micro       `json:"price"`
	Earn         Micro       `json:"earn"`
	Fee          Micro       `json:"fee"`
	Buyer        int64       `json:"buyer"`
	Seller       int64       `json:"seller"`
	Node         int64       `json:"node"` // the serving node's key id
	PendingUntil *time.Time  `json:"pendingUntil,omitempty"`
	Entries      []EntryJSON `json:"entries"`
	SettledAt    time.Time   `json:"settledAt"`
}

// ReleasedData is the data of credits.released (event owner: the buyer).
type ReleasedData struct {
	Hold       string    `json:"hold"`
	HoldID     int64     `json:"holdId"`
	Model      string    `json:"model"`
	SizeClass  SizeClass `json:"sizeClass"`
	Amount     Micro     `json:"amount"` // what the hold had reserved and gave back
	Buyer      int64     `json:"buyer"`
	Reason     string    `json:"reason"` // Release*
	ReleasedAt time.Time `json:"releasedAt"`
}

// GrantedData is the data of credits.granted (event owner: the receiving owner).
type GrantedData struct {
	Entry     EntryJSON  `json:"entry"`
	Ref       string     `json:"ref"`
	Tag       string     `json:"tag"`
	Memo      string     `json:"memo"`
	Actor     string     `json:"actor"`
	ExpiresAt *time.Time `json:"expiresAt"` // always null for now
}

// AdjustedData is the data of credits.adjusted (event owner: the owner of the first entry).
type AdjustedData struct {
	Ref      string      `json:"ref"`
	Reason   string      `json:"reason"`
	Actor    string      `json:"actor"`
	Reverses int64       `json:"reverses,omitempty"` // a reversal: the earn entry it reverses
	Entries  []EntryJSON `json:"entries"`
}

// AvailableData is the data of credits.available (event owner: the seller).
type AvailableData struct {
	Entry       int64     `json:"entry"` // the earn entry
	Amount      Micro     `json:"amount"`
	AvailableAt time.Time `json:"availableAt"`
}

// FreezeData is the data of credits.frozen and credits.unfrozen (event owner: the frozen owner).
type FreezeData struct {
	Freeze int64     `json:"freeze"`
	Ref    string    `json:"ref"`
	Node   int64     `json:"node,omitempty"` // a node's key id; absent = every node of the owner
	Reason string    `json:"reason"`
	Actor  string    `json:"actor"`
	Lots   int       `json:"lots"`   // pending lots frozen or unfrozen
	Amount Micro     `json:"amount"` // their total
	At     time.Time `json:"at"`
}

// CanaryData is the data of credits.canary (event owner: the node's owner).
type CanaryData struct {
	Result    int64   `json:"result"`
	Node      int64   `json:"node"`
	Model     string  `json:"model"`
	OK        bool    `json:"ok"`
	LatencyMS float64 `json:"latencyMs"`
	Reason    string  `json:"reason,omitempty"`
	Freeze    int64   `json:"freeze,omitempty"` // the freeze a failed probe placed
}

// PricesData is the data of credits.prices (event owner: 0).
type PricesData struct {
	Version      string    `json:"version"`
	EffectiveAt  time.Time `json:"effectiveAt"`
	Models       int       `json:"models"`
	WelcomeGrant Micro     `json:"welcomeGrant"`
}
