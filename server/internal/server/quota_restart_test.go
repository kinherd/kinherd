// SPDX-License-Identifier: Apache-2.0

package server

import (
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/store"
)

// Requests refused at the daily quota are in the usage people see and not in the number a restarted hub starts from.
func TestDailyQuotaAfterRestart(t *testing.T) {
	e := newEnv(t, nil)
	_, key := e.adminKeyFor(store.HomeOwner, `{"name":"app","dailyQuota":3}`)
	for i := range 10 {
		if r := e.do("GET", "/v1/models", key, nil); (r.status == 200) != (i < 3) {
			t.Fatalf("request %d: %d %s", i, r.status, r.body)
		}
	}
	e.st.Flush()
	today := store.Day(time.Now())
	if u, err := e.st.UsageOf(today, store.HomeOwner); err != nil || len(u) == 0 || u[0].Key != "app" || u[0].Requests != 10 || u[0].Errors != 7 {
		t.Errorf("usage %+v %v", u, err)
	}
	restarted := auth.New(e.st, e.cfg.KeyPepper, adminKey, 60)
	p := *restarted.Authenticate(key)
	p.DailyQuota = 5
	for i := range 3 {
		if d := restarted.Admit(&p); (d == nil) != (i < 2) {
			t.Errorf("request %d after the restart, with a quota of 5 and 3 used: %+v", i, d)
		}
	}
}
