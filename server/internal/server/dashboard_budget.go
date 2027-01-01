// SPDX-License-Identifier: Apache-2.0

package server

import (
	"fmt"
	"time"

	"kinherd.dev/hub/server/internal/store"
)

// keyBudgetView is a key's owner, team, spend and caps on the dashboard's Keys page.
type keyBudgetView struct {
	Owner      int64
	Team       string
	Spent      string
	Max        string
	Period     string // "" for none
	Percent    string
	TeamBudget string // "spent / max period" of the team's cap
	TPM        int
}

// keyBudgets computes the Keys page's budget column (client keys only; node keys never spend).
func (d *dashboard) keyBudgets(keys []store.Key) (map[int64]*keyBudgetView, error) {
	out := map[int64]*keyBudgetView{}
	now := time.Now()
	for _, k := range keys {
		v := &keyBudgetView{Owner: k.Owner}
		out[k.ID] = v
		if k.Kind != store.KindClient || k.RevokedAt != nil {
			continue
		}
		ks, ts, err := d.s.st.KeyBudget(k.ID, k.Name, now)
		if err != nil {
			return nil, err
		}
		v.Spent = ks.Spent.String()
		if ks.MaxBudget != nil {
			v.Max = ks.MaxBudget.String()
			if ks.Period != store.PeriodNone {
				v.Period = ks.Period
			}
			if ks.Percent != nil {
				v.Percent = fmt.Sprintf("%.0f%%", *ks.Percent)
			}
		}
		if k.Limits != nil {
			v.Team, v.TPM = k.Limits.TeamName, k.Limits.TPMLimit
		}
		if ts != nil && ts.MaxBudget != nil {
			v.TeamBudget = ts.Spent.String() + " / " + ts.MaxBudget.String()
			if ts.Period != store.PeriodNone {
				v.TeamBudget += " " + ts.Period
			}
		}
	}
	return out, nil
}
