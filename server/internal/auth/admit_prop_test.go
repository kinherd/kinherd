// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"math/rand/v2"
	"strconv"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/store"
)

// TestAdmitModel checks Admit against a model over random request streams that cross UTC midnight: a request is
// admitted exactly when fewer than RatePerMin admitted requests lie in the last minute and fewer than DailyQuota
// were admitted that UTC day. The rate limit is checked first. Refused requests count against neither limit (the
// bug fixed when a refusal took a rate slot).
func TestAdmitModel(t *testing.T) {
	for seed := uint64(1); seed <= 40; seed++ {
		r := rand.New(rand.NewPCG(seed, 9))
		st, a := setup(t)
		now := time.Date(2026, 12, 5, 23, 40, 0, 0, time.UTC)
		a.SetClock(func() time.Time { return now })
		rate, quota := 1+r.IntN(6), 1+r.IntN(20)
		_, secret, err := st.CreateKey("pepper", store.NewKey{Name: "k" + strconv.FormatUint(seed, 10), RatePerMin: rate, DailyQuota: quota})
		if err != nil {
			t.Fatal(err)
		}
		p := a.Authenticate(secret)
		var admitted []time.Time
		for step := 0; step < 300; step++ {
			now = now.Add(time.Duration(r.IntN(25)) * time.Second) // whole seconds: requests land exactly one minute apart
			inMinute, today := 0, 0
			for _, at := range admitted {
				if now.Sub(at) < time.Minute {
					inMinute++
				}
				if store.Day(at) == store.Day(now) {
					today++
				}
			}
			want := ""
			switch {
			case inMinute >= rate:
				want = "rate_limited"
			case today >= quota:
				want = "quota_exceeded"
			}
			got := ""
			if d := a.Admit(p); d != nil {
				got = d.Code.Name
			}
			if got != want {
				t.Fatalf("seed %d step %d (rate %d, quota %d, %d in the last minute, %d today): Admit = %q, model wants %q",
					seed, step, rate, quota, inMinute, today, got, want)
			}
			if got == "" {
				admitted = append(admitted, now)
			}
		}
	}
}
