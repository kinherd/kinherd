// SPDX-License-Identifier: Apache-2.0

package credits

import (
	"strconv"
	"time"
)

// The credits ledger (docs/CREDITS.md): append-only entries beside the double-entry ledger accounts, holds that
// are reserved atomically with dispatch, settled on a result or released, and earnings that stay pending for a
// while before they can be spent.

// Entry kinds. A settlement writes spend (buyer, negative), earn (seller, positive) and fee (platform, positive)
// in one transaction, and the three always sum to zero.
const (
	KindSpend      = "spend"
	KindEarn       = "earn"
	KindFee        = "fee"
	KindGrant      = "grant"
	KindAdjustment = "adjustment"
	KindExpiry     = "expiry" // reserved: grant lots do not expire yet
)

// States of an earn entry's pending lot.
const (
	LotPending   = "pending"
	LotFrozen    = "frozen"
	LotAvailable = "available"
	LotReversed  = "reversed"
)

// Reasons a hold is released instead of settled (credits.released "reason").
const (
	ReleaseNotServed   = "not_served"   // node error, lost node, timeout, cancel, a non-2xx result
	ReleaseExpired     = "expired"      // nobody settled it before it expired
	ReleaseEarnCap     = "earn_cap"     // the seller reached a daily or per-pair earn cap
	ReleaseSameNetwork = "same_network" // buyer and seller share a client network: no credits move
	ReleaseFrozen      = "frozen"       // the seller's node or account was frozen while the request ran
	ReleaseOwn         = "own"          // served by the buyer's own or a group-shared device
)

// Grant tags.
const (
	TagWelcome  = "welcome"
	TagOperator = "operator"
)

// WelcomeRef is the idempotency key of an account's welcome grant: the hub and an operator's backfill use the
// same one, so an account never gets it twice.
func WelcomeRef(owner int64) string { return "welcome:" + strconv.FormatInt(owner, 10) }

// PlatformOwner is the owner id of fee entries (the platform account, a sink).
const PlatformOwner int64 = 0

// Split divides a settled price into what the seller earns and the fee: earn = floor(price × (10000 − feeBps) /
// 10000), fee = price − earn, so nothing is lost to rounding.
func Split(price Micro, feeBps int64) (earn, fee Micro) {
	if price <= 0 {
		return 0, 0
	}
	feeBps = min(max(feeBps, 0), 10000)
	earn = price.MulDiv(10000-feeBps, 10000)
	return earn, price - earn
}

// EarnPolicy is how earnings are held back and capped (market.earnPendingHours and the rest).
type EarnPolicy struct {
	Pending      time.Duration // an earn stays pending this long (0: available at once)
	PendingYoung time.Duration // ... and this long when the seller's account is younger than YoungAge
	YoungAge     time.Duration
	MaxPerDay    Micro // most one owner earns per UTC day (0: no cap)
	PairShare    int64 // percent of MaxPerDay one buyer may pay one seller per UTC day (0: no per-pair cap)
}

// PendingFor is how long an earn of a seller whose account was created at created stays pending at now.
func (p EarnPolicy) PendingFor(created, now time.Time) time.Duration {
	if p.YoungAge > 0 && now.Sub(created) < p.YoungAge && p.PendingYoung > p.Pending {
		return p.PendingYoung
	}
	return p.Pending
}

// PairCap is the most one buyer may pay one seller per UTC day (0: no cap).
func (p EarnPolicy) PairCap() Micro {
	if p.MaxPerDay <= 0 || p.PairShare <= 0 || p.PairShare >= 100 {
		return 0
	}
	return p.MaxPerDay.MulDiv(p.PairShare, 100)
}
