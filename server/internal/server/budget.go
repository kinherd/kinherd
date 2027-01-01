// SPDX-License-Identifier: Apache-2.0

package server

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/jsonobj"
	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/internal/webhook"
)

// Budgets, teams and token limits (docs/SERVER.md, "Budgets, teams and alerts"). The hard guarantee is in the
// store: Reserve refuses a hold that would take the key's or its team's spend in the current window over the cap,
// inside the ledger transaction. The checks here only pick offers that fit and explain refusals early.

// budgetLeft is the most p may still reserve: min over the key's and its team's caps. limited is false when
// neither has one; binding is the cap that leaves the least.
func (s *Server) budgetLeft(p *auth.Principal) (left credits.Micro, limited bool, binding store.BudgetState, err error) {
	if p == nil || p.Kind == auth.KindAdmin || p.KeyID == 0 {
		return 0, false, binding, nil
	}
	ks, ts, err := s.st.KeyCaps(p.KeyID, p.Name, time.Now())
	if err != nil {
		return 0, false, binding, err
	}
	for _, st := range []*store.BudgetState{ks, ts} {
		if st == nil || st.Remaining == nil {
			continue
		}
		if !limited || *st.Remaining < left {
			left, limited, binding = *st.Remaining, true, *st
		}
	}
	return left, limited, binding, nil
}

// budgetMessage explains a refusal by cap st for a call that needs at least need credits.
func budgetMessage(st store.BudgetState, need credits.Micro) (string, int) {
	what := st.Scope + " " + st.Name
	if st.Period != store.PeriodNone {
		what += " " + st.Period
	}
	msg := fmt.Sprintf("%s budget of %s credits would be exceeded: %s spent or reserved, this call needs %s", what, *st.MaxBudget, st.Spent, need)
	retry := 0
	if st.ResetAt != nil {
		msg += "; resets at " + st.ResetAt.UTC().Format(time.RFC3339)
		retry = int(time.Until(*st.ResetAt).Seconds()) + 1
	}
	return msg, retry
}

// withinBudget drops priced offers that the key's and team's remaining budgets cannot cover, and fails with
// budget_exceeded (and the seconds until the binding window resets) when none is left. Free offers always stay.
func (s *Server) withinBudget(b buyer, os []offer) ([]offer, *apierr.Failure) {
	if !anyPriced(os) {
		return os, nil
	}
	left, limited, binding, err := s.budgetLeft(b.p)
	if err != nil {
		return nil, apierr.Fail(apierr.Unavailable, "could not read the budget; try again")
	}
	if !limited {
		return os, nil
	}
	out := upTo(os, left)
	if len(out) == 0 {
		s.metrics.BudgetDenied(binding.Scope)
		if binding.MaxBudget != nil {
			s.budgetReached(b.p.Owner, binding.Scope, binding.ID, *binding.MaxBudget, binding.ResetAt)
		}
		if s.alerts != nil {
			s.alerts.enqueue(b.p.KeyID)
		}
		msg, retry := budgetMessage(binding, cheapest(os))
		return nil, apierr.Fail(apierr.BudgetExceeded, "%s", msg).Retry(retry)
	}
	return out, nil
}

// budgetRetry is the Retry-After of a budget refusal from the store.
func (s *Server) budgetRetry(p *auth.Principal) int {
	s.metrics.BudgetDenied("reserve")
	_, _, binding, err := s.budgetLeft(p)
	if err != nil || binding.ResetAt == nil {
		return 0
	}
	return int(time.Until(*binding.ResetAt).Seconds()) + 1
}

// --- API ---

// budgetReport writes the spend of owner's keys and teams (?period= to report every row in that period's window).
func (s *Server) budgetReport(w http.ResponseWriter, r *http.Request, owner int64) {
	period := r.URL.Query().Get("period")
	keys, teams, err := s.st.BudgetReport(owner, period, time.Now())
	if err != nil {
		if !store.ValidPeriod(period) {
			apierr.Write(w, apierr.BadRequest, err.Error())
			return
		}
		apierr.Write(w, apierr.Internal, "budget query failed")
		return
	}
	writeJSON(w, 200, map[string]any{"owner": owner, "period": period, "keys": keys, "teams": teams})
}

// alertsAPI is GET|PUT /v1/admin/owners/{id}/alerts.
func (s *Server) alertsAPI(w http.ResponseWriter, r *http.Request, owner int64) {
	switch r.Method {
	case http.MethodGet:
	case http.MethodPut:
		body, ok := readBody(w, r, 8<<10, apierr.Write)
		if !ok {
			return
		}
		var in struct {
			Thresholds []int   `json:"thresholds"`
			WebhookURL *string `json:"webhookUrl"`
			Format     *string `json:"format"`
			Enabled    *bool   `json:"enabled"`
		}
		if err := jsonobj.DecodeStrict(body, &in); err != nil {
			apierr.Write(w, apierr.BadRequest, "body: "+err.Error())
			return
		}
		c, err := s.st.AlertConfigOf(owner)
		if err != nil {
			apierr.Write(w, apierr.Internal, "alerts query failed")
			return
		}
		if in.Thresholds != nil {
			c.Thresholds = in.Thresholds
		}
		if in.WebhookURL != nil {
			u := strings.TrimSpace(*in.WebhookURL)
			if u != "" {
				if err := webhook.Validate(r.Context(), u, s.cfg.Alerts.AllowPrivateWebhooks); err != nil {
					apierr.Write(w, apierr.BadRequest, "webhookUrl: "+err.Error())
					return
				}
			}
			c.WebhookURL = u
		}
		if in.Format != nil {
			c.Format = *in.Format
		}
		if in.Enabled != nil {
			c.Enabled = *in.Enabled
		}
		if _, err := s.st.SetAlertConfig(c); err != nil {
			apierr.Write(w, apierr.BadRequest, err.Error())
			return
		}
	default:
		notAllowed(w, "GET, PUT", false)
		return
	}
	c, err := s.st.AlertConfigOf(owner)
	if err != nil {
		apierr.Write(w, apierr.Internal, "alerts query failed")
		return
	}
	writeJSON(w, 200, map[string]any{"alerts": alertJSON(c)})
}

// alertJSON shows the config with the webhook URL's path and query masked (they often carry a secret token).
func alertJSON(c store.AlertConfig) map[string]any {
	return map[string]any{"owner": c.Owner, "thresholds": c.Thresholds, "webhookUrl": maskURL(c.WebhookURL), "webhookSet": c.WebhookURL != "",
		"format": c.Format, "enabled": c.Enabled}
}
