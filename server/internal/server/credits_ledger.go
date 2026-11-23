// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/store"
)

// The credits ledger's server side (docs/CREDITS.md): the earn policy from the config, the welcome grant of a
// new account, and the loop that makes pending earnings available.

// earnPolicy is the market's pending windows and earn caps.
func (s *Server) earnPolicy() credits.EarnPolicy {
	m := s.cfg.Market
	return credits.EarnPolicy{
		Pending:      time.Duration(m.EarnPendingHours) * time.Hour,
		PendingYoung: time.Duration(m.EarnPendingYoungDays) * 24 * time.Hour,
		YoungAge:     time.Duration(m.YoungAccountDays) * 24 * time.Hour,
		MaxPerDay:    credits.FromFloat(m.MaxEarnPerDay),
		PairShare:    int64(m.PairSharePercent),
	}
}

// welcomeGrant gives a new account the current price table's welcome grant (idempotent per owner,
// credits.WelcomeRef). Called after account.created; a failure is logged, never returned.
func (s *Server) welcomeGrant(owner int64) {
	if !s.creditsMode() || owner <= 0 {
		return
	}
	now := time.Now()
	t, ok := s.priceTable(now)
	if !ok || t.Welcome <= 0 {
		return
	}
	_, dup, err := s.led().GrantCredits(store.CreditGrant{Owner: owner, Amount: t.Welcome, Ref: credits.WelcomeRef(owner), Tag: credits.TagWelcome,
		Memo: "welcome grant", Actor: "policy"}, now)
	if err != nil {
		slog.Error("welcome grant failed", "owner", owner, "err", err)
		return
	}
	if !dup {
		s.creditsNudge()
	}
}

// creditsSweepEvery is how often creditsLoop makes due pending earnings available.
const creditsSweepEvery = time.Minute

// led is the credits ledger (the store, or a fake a test installed with setLedger).
func (s *Server) led() creditLedger {
	s.ledgerMu.RLock()
	defer s.ledgerMu.RUnlock()
	return s.ledger
}

// setLedger replaces the credits ledger (tests only; safe while background loops run).
func (s *Server) setLedger(l creditLedger) {
	s.ledgerMu.Lock()
	s.ledger = l
	s.ledgerMu.Unlock()
}

// creditsLoop makes due pending earnings available, at start and then every minute, while credits mode is on.
func (s *Server) creditsLoop(ctx context.Context) {
	if !s.creditsMode() {
		return
	}
	t := time.NewTicker(creditsSweepEvery)
	defer t.Stop()
	for {
		s.sweepCredits(time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// sweepCredits matures every pending lot due at now (in batches of 1000) and returns how many.
func (s *Server) sweepCredits(now time.Time) int {
	total := 0
	for {
		n, err := s.led().MaturePending(now, 1000)
		if err != nil {
			if !errors.Is(err, store.ErrNotBuilt) {
				slog.Error("maturing pending earnings failed", "err", err)
			}
			break
		}
		total += n
		if n < 1000 {
			break
		}
	}
	if total > 0 {
		slog.Info("pending earnings available", "lots", total)
		s.creditsNudge()
	}
	return total
}

// creditsNudge wakes the event deliverer after a ledger call recorded events in its transaction.
func (s *Server) creditsNudge() {
	if s.events != nil {
		s.events.nudge()
	}
}

// pairDetailDays is how long the ledger keeps who paid whom (docs/CREDITS.md §5): older entries keep their
// amounts but lose the counterparty, and older per-pair earn counters go.
const pairDetailDays = 90

// pruneCreditDetail applies pairDetailDays (hourly, beside the ticket pruning).
func (s *Server) pruneCreditDetail(now time.Time) {
	n, p, err := s.st.PruneCreditDetail(pairDetailDays, now)
	switch {
	case err != nil:
		slog.Error("credits pair-detail retention failed", "err", err)
	case n > 0 || p > 0:
		slog.Info("credits pair detail cut", "entries", n, "pairCounters", p, "days", pairDetailDays)
	}
}
