// SPDX-License-Identifier: Apache-2.0

package server

import (
	"sync"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/store"
)

// uiLedger is the part of the credits ledger the owner API and the account pages read, with canned answers. It
// records which owners were asked about, so tests can show every read is scoped to the caller.
type uiLedger struct {
	creditLedger // the rest: nil, a test that reaches it panics
	mu           sync.Mutex
	sum          map[int64]store.CreditSummary
	entries      map[int64][]store.CreditEntry
	daily        store.CreditDaily
	err          error
	asked        []int64
}

// MaturePending answers nothing due: the hub's background sweep may run after the test swapped the ledger in.
func (l *uiLedger) MaturePending(time.Time, int) (int, error) { return 0, nil }

func (l *uiLedger) note(o int64) {
	l.mu.Lock()
	l.asked = append(l.asked, o)
	l.mu.Unlock()
}

func (l *uiLedger) CreditSummary(owner int64, _ credits.EarnPolicy, _ time.Time) (store.CreditSummary, error) {
	l.note(owner)
	if l.err != nil {
		return store.CreditSummary{}, l.err
	}
	s := l.sum[owner]
	s.Owner = owner
	return s, nil
}

func (l *uiLedger) CreditEntries(owner, before int64, limit int) ([]store.CreditEntry, error) {
	l.note(owner)
	if l.err != nil {
		return nil, l.err
	}
	var out []store.CreditEntry
	for _, e := range l.entries[owner] { // stored newest first
		if before == 0 || e.ID < before {
			out = append(out, e)
		}
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (l *uiLedger) CreditDaily(owner int64, _ time.Time) (store.CreditDaily, error) {
	l.note(owner)
	return l.daily, l.err
}

// creditsUIEnv is an account env in credits mode with the canned ledger installed.
func creditsUIEnv(t *testing.T, mut func(*config.Config)) (*env, *uiLedger) {
	t.Helper()
	e := accountEnv(t, func(c *config.Config) {
		c.Accounts.Registration = store.RegistrationOpen
		c.Market.Enabled = true
		c.Market.PriceTable = true
		if mut != nil {
			mut(c)
		}
	})
	l := &uiLedger{sum: map[int64]store.CreditSummary{}, entries: map[int64][]store.CreditEntry{}}
	e.srv.setLedger(l)
	return e, l
}

// creditsUser registers an account and returns its browser and owner id.
func creditsUser(e *env, handle string) (*acctBrowser, int64) {
	b := e.acctBrowser()
	b.register(newAuthenticator(), handle, "")
	us, _ := e.st.Users()
	for _, u := range us {
		if u.Handle == handle {
			return b, u.Owner
		}
	}
	e.t.Fatalf("no user %s", handle)
	return nil, 0
}
