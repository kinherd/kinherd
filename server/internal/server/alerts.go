// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"sync"
	"time"

	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/internal/webhook"
)

// Budget alerts (docs/SERVER.md, "Budgets, teams and alerts"). Every reservation of a key (and every refusal by a
// budget) enqueues the key, without blocking; a background worker compares the key's and its team's spend with the
// owner's thresholds and fires each threshold at most once per key/team and budget window (claimed in the
// database, so restarts and concurrent checks never repeat one). A fired alert writes an audit entry, counts in
// aigateway_budget_alerts_total and, when the owner configured one, posts a webhook (json or Slack) with a timeout
// and retries on its own goroutine.

type alerter struct {
	s       *Server
	ch      chan int64
	mu      sync.Mutex
	queued  map[int64]bool
	client  *http.Client
	sem     chan struct{} // concurrent webhook deliveries
	backoff time.Duration // first retry delay (doubles)
	retries int
}

func newAlerter(s *Server) *alerter {
	a := &alerter{s: s, ch: make(chan int64, 1024), queued: map[int64]bool{}, sem: make(chan struct{}, 4), backoff: time.Second, retries: 3}
	a.client = webhook.Client(s.cfg.Alerts.AllowPrivateWebhooks)
	return a
}

// enqueue schedules a check of key id; it never blocks (a full queue drops the check: the next reservation of
// the key enqueues it again).
func (a *alerter) enqueue(id int64) {
	if id == 0 {
		return
	}
	a.mu.Lock()
	if a.queued[id] {
		a.mu.Unlock()
		return
	}
	a.queued[id] = true
	a.mu.Unlock()
	select {
	case a.ch <- id:
	default:
		a.mu.Lock()
		delete(a.queued, id)
		a.mu.Unlock()
	}
}

func (a *alerter) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case id := <-a.ch:
			a.mu.Lock()
			delete(a.queued, id)
			a.mu.Unlock()
			a.check(ctx, id)
		}
	}
}

// alertEvent is one threshold crossing.
type alertEvent struct {
	Owner     store.Owner
	State     store.BudgetState
	Threshold int
	At        time.Time
}

func (a *alerter) check(ctx context.Context, id int64) {
	k, err := a.s.st.KeyByID(id)
	if err != nil {
		return
	}
	cfg, err := a.s.st.AlertConfigOf(k.Owner)
	if err != nil || !cfg.Enabled {
		return
	}
	ks, ts, err := a.s.st.KeyBudget(id, k.Name, time.Now())
	if err != nil {
		slog.Warn("budget alert check failed", "key", k.Name, "err", err)
		return
	}
	th := append([]int{}, cfg.Thresholds...)
	sort.Ints(th)
	owner, _ := a.s.st.Owner(k.Owner)
	for _, st := range []*store.BudgetState{&ks, ts} {
		if st == nil || st.MaxBudget == nil || st.Percent == nil {
			continue
		}
		for _, t := range th {
			if *st.Percent < float64(t) {
				break
			}
			claimed, err := a.s.st.ClaimAlert(st.Scope, st.ID, st.WindowStart, t, st.Spent, *st.MaxBudget)
			if err != nil {
				slog.Warn("budget alert claim failed", "err", err)
				return
			}
			if claimed {
				a.fire(ctx, cfg, alertEvent{Owner: owner, State: *st, Threshold: t, At: time.Now().UTC()})
			}
		}
	}
}

func (e alertEvent) text() string {
	st := e.State
	period := ""
	if st.Period != store.PeriodNone {
		period = " " + st.Period
	}
	m := fmt.Sprintf("Budget alert: %s %s (owner %s) reached %d%% of its%s budget: %s of %s credits spent or reserved", st.Scope, st.Name,
		e.Owner.Name, e.Threshold, period, st.Spent, *st.MaxBudget)
	if st.ResetAt != nil {
		m += "; resets " + st.ResetAt.UTC().Format(time.RFC3339)
	}
	return m
}

func (a *alerter) fire(ctx context.Context, cfg store.AlertConfig, e alertEvent) {
	a.s.metrics.AlertFired(e.State.Scope, e.Threshold)
	name := e.State.Name
	if e.State.Scope == "team" {
		name = "team:" + name
	}
	a.s.st.Record(store.Entry{Time: e.At, Key: name, IP: "hub", Method: "ALERT", Endpoint: fmt.Sprintf("budget %s %d%%", e.State.Scope, e.Threshold),
		Status: 200, RequestID: randomToken()[:16], Source: store.SourceBudgetAlert, Owner: e.Owner.ID})
	slog.Info("budget alert", "scope", e.State.Scope, "name", e.State.Name, "owner", e.Owner.ID, "threshold", e.Threshold, "spent", e.State.Spent.String())
	if cfg.WebhookURL == "" {
		return
	}
	body, err := webhookBody(cfg.Format, e)
	if err != nil {
		return
	}
	select {
	case a.sem <- struct{}{}:
	default:
		a.s.metrics.Webhook("dropped")
		slog.Warn("budget alert webhook dropped: too many deliveries in flight", "owner", e.Owner.ID)
		return
	}
	a.s.goBG(func() { // Drain waits for deliveries (they stop at once when the hub's context ends)
		defer func() { <-a.sem }()
		a.deliver(ctx, cfg.WebhookURL, body)
	})
}

// deliver posts body with a 5 s timeout per attempt and retries with doubling delays (on transport errors, 429
// and 5xx).
func (a *alerter) deliver(ctx context.Context, u string, body []byte) {
	delay := a.backoff
	for attempt := 1; ; attempt++ {
		actx, cancel := context.WithTimeout(ctx, 5*time.Second)
		req, err := http.NewRequestWithContext(actx, http.MethodPost, u, bytes.NewReader(body))
		if err != nil {
			cancel()
			a.s.metrics.Webhook("failed")
			return
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "aigateway-budget-alerts")
		resp, err := a.client.Do(req)
		status := 0
		if err == nil {
			status = resp.StatusCode
			resp.Body.Close()
		}
		cancel()
		if err == nil && status >= 200 && status < 300 {
			a.s.metrics.Webhook("ok")
			return
		}
		retryable := err != nil || status == 429 || status >= 500
		if !retryable || attempt >= a.retries {
			a.s.metrics.Webhook("failed")
			slog.Warn("budget alert webhook failed", "host", webhook.HostOf(u), "status", status, "attempts", attempt, "err", webhook.ErrString(err))
			return
		}
		select {
		case <-ctx.Done():
			a.s.metrics.Webhook("failed")
			return
		case <-time.After(delay):
		}
		delay *= 2
	}
}

func webhookBody(format string, e alertEvent) ([]byte, error) {
	if format == store.AlertSlack {
		return json.Marshal(map[string]string{"text": e.text()})
	}
	st := e.State
	return json.Marshal(map[string]any{"type": "budget_alert", "at": e.At, "owner": map[string]any{"id": e.Owner.ID, "name": e.Owner.Name},
		"scope": st.Scope, "id": st.ID, "name": st.Name, "threshold": e.Threshold, "percent": st.Percent, "spent": st.Spent,
		"maxBudget": st.MaxBudget, "budgetPeriod": st.Period, "windowStart": st.WindowStart, "resetAt": st.ResetAt, "message": e.text()})
}

// maskURL shows scheme and host of a webhook URL and hides the rest (Slack webhook paths are secrets).
func maskURL(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "…"
	}
	if u.Path == "" || u.Path == "/" {
		return u.Scheme + "://" + u.Host
	}
	return u.Scheme + "://" + u.Host + "/…"
}
