// SPDX-License-Identifier: Apache-2.0

package server

import (
	"time"

	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/store"
)

// The credits ledger as the market, the owner API and the account pages use it (docs/CREDITS.md). *store.Store
// implements it; tests may put a fake in Server.ledger.

type creditLedger interface {
	Reserve(r store.HoldRequest) (store.Hold, error)
	SettleHold(ref string, st store.CreditSettlement, pol credits.EarnPolicy, now time.Time) (store.SettleResult, error)
	ReleaseHold(ref, reason string, now time.Time) (store.Hold, error)
	CanEarn(seller, buyer, nodeKey int64, amount credits.Micro, pol credits.EarnPolicy, now time.Time) (bool, string, error)
	Frozen(owner, nodeKey int64) (bool, error)

	CreditSummary(owner int64, pol credits.EarnPolicy, now time.Time) (store.CreditSummary, error)
	CreditEntries(owner, before int64, limit int) ([]store.CreditEntry, error)
	CreditDaily(owner int64, since time.Time) (store.CreditDaily, error)

	GrantCredits(g store.CreditGrant, now time.Time) (store.CreditEntry, bool, error)
	AdjustCredits(a store.CreditAdjustment, now time.Time) ([]store.CreditEntry, bool, error)
	ReverseEarn(r store.CreditReversal, now time.Time) ([]store.CreditEntry, bool, error)
	FreezeCredits(f store.CreditFreeze, now time.Time) (store.CreditFreezeRow, bool, error)
	LiftFreeze(id int64, actor string, now time.Time) (store.CreditFreezeRow, error)
	CreditFreezes(active bool, limit int) ([]store.CreditFreezeRow, error)
	RecordCanary(c store.CanaryResult, now time.Time) (store.CanaryRow, bool, error)
	CanaryResults(limit int) ([]store.CanaryRow, error)
	MaturePending(now time.Time, limit int) (int, error)
	CreditEntriesAfter(after int64, limit int, owner int64) ([]store.CreditEntry, error)
	CreditBalances(after int64, limit int) ([]store.CreditBalance, error)
	CreditCheck() error
}

// priceBook stores the pushed price tables.
type priceBook interface {
	PutPriceTable(t credits.PriceTable, now time.Time) (bool, error)
	CurrentPriceTable(now time.Time) (store.PriceTableRow, bool, error)
	PriceTables(limit int) ([]store.PriceTableRow, error)
}

var (
	_ creditLedger = (*store.Store)(nil)
	_ priceBook    = (*store.Store)(nil)
)
