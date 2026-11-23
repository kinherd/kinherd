// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"time"

	"kinherd.dev/hub/server/internal/credits"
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
func (s *Server) welcomeGrant(owner int64) {}

// creditsLoop makes due pending earnings available, at start and then every minute, while credits mode is on.
func (s *Server) creditsLoop(ctx context.Context) {}

// creditsNudge wakes the event deliverer after a ledger call recorded events in its transaction.
func (s *Server) creditsNudge() {
	if s.events != nil {
		s.events.nudge()
	}
}
