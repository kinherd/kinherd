// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"strconv"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/store"
)

// Teams and token limits (docs/SERVER.md, "Budgets, teams and alerts"). A team's rate limit is a sliding
// one-minute window shared by its keys (bucket teamBucket(id) in the same maps as the keys' windows, which key names
// can never collide with), and reserved direct-ticket uses count against it like against the key's. Token limits
// count the tokens nodes report (protocol "usage") in a sliding minute: a request is refused while the window is
// already at or over the limit, so one large answer can overshoot it once but not twice.

type tokenUse struct {
	at time.Time
	n  int64
}

func teamBucket(id int64) string { return "\x00team:" + strconv.FormatInt(id, 10) }

// principal builds the principal of key k, with its limits and team. nil when the limits cannot be read (fail
// closed: a team's model allow-list and an account's limits must never be skipped).
func (a *Authenticator) principal(k store.Key) *Principal {
	p := &Principal{KeyID: k.ID, Name: k.Name, Kind: k.Kind, Scopes: k.Scopes, RatePerMin: k.RatePerMin, DailyQuota: k.DailyQuota,
		Owner: k.Owner, Routing: k.Routing, MaxPrice: k.MaxPrice, Reach: k.Reach, Local: k.Local, Shared: k.Shared}
	l, err := a.st.KeyLimitsOf(k.ID)
	if err != nil {
		return nil
	}
	p.TPMLimit = l.TPMLimit
	if k.Owner > store.HomeOwner && k.Kind == store.KindClient { // a self-service account (docs/ACCOUNTS.md): its limits cap all of its keys together
		al, ok, err := a.st.ReadAccountLimits(k.Owner)
		if err != nil {
			return nil
		}
		if ok {
			p.AccountRatePerMin, p.AccountDailyQuota = al.RatePerMin, al.DailyQuota
			p.AccountMonthlyBytes, p.AccountMaxInFlight = al.MonthlyBytes, al.MaxInFlight
			if p.RatePerMin == 0 { // no value of its own: the account's, always the present one
				p.RatePerMin = al.RatePerMin
			}
			if p.DailyQuota == 0 {
				p.DailyQuota = al.DailyQuota
			}
		}
	}
	if p.RatePerMin == 0 {
		p.RatePerMin = a.defaultRate
	}
	if l.Team != 0 {
		t, err := a.st.Team(k.Owner, l.Team)
		if err != nil {
			return nil
		}
		p.Team = &t
	}
	return p
}

func pruneRate(q []time.Time, now time.Time) []time.Time {
	cut := 0
	for cut < len(q) && now.Sub(q[cut]) >= time.Minute {
		cut++
	}
	return q[cut:]
}

func (a *Authenticator) tokensLocked(bucket string, now time.Time) (int64, []tokenUse) {
	q := a.tokens[bucket]
	cut := 0
	for cut < len(q) && now.Sub(q[cut].at) >= time.Minute {
		cut++
	}
	q = q[cut:]
	if len(q) == 0 {
		delete(a.tokens, bucket)
	} else {
		a.tokens[bucket] = q
	}
	var sum int64
	for _, u := range q {
		sum += u.n
	}
	return sum, q
}

// tokenDenial refuses when bucket's tokens in the last minute reached limit; Retry-After is when enough of them
// leave the window to fall below it.
func (a *Authenticator) tokenDenial(bucket, who string, limit int, now time.Time) *Denial {
	if limit <= 0 {
		return nil
	}
	sum, q := a.tokensLocked(bucket, now)
	if sum < int64(limit) {
		return nil
	}
	wait := time.Minute
	for _, u := range q {
		sum -= u.n
		if sum < int64(limit) {
			wait = time.Minute - now.Sub(u.at)
			break
		}
	}
	return &Denial{apierr.TokenRateLimited, who + "token limit of " + itoa(limit) + " tokens/min reached", int((wait + time.Second - 1) / time.Second), "", ""}
}

// limitsDenialLocked checks the team's rate limit and the key's and team's token limits.
func (a *Authenticator) limitsDenialLocked(p *Principal, now time.Time) *Denial {
	if t := p.Team; t != nil && t.RatePerMin > 0 {
		b := teamBucket(t.ID)
		q := pruneRate(a.rate[b], now)
		a.rate[b] = q
		if len(q)+a.outstandingLocked(b, now) >= t.RatePerMin {
			wait := time.Minute
			if len(q) > 0 {
				wait = time.Minute - now.Sub(q[0])
			}
			return &Denial{apierr.RateLimited, "team " + t.Name + " rate limit of " + itoa(t.RatePerMin) + " requests/min exceeded",
				int((wait + time.Second - 1) / time.Second), "team", ""}
		}
	}
	if d := a.tokenDenial(p.Name, "", p.TPMLimit, now); d != nil {
		return d
	}
	if t := p.Team; t != nil {
		if d := a.tokenDenial(teamBucket(t.ID), "team "+t.Name+" ", t.TPMLimit, now); d != nil {
			return d
		}
	}
	return nil
}

// teamCountLocked counts n requests against the team's rate limit.
func (a *Authenticator) teamCountLocked(p *Principal, now time.Time, n int) {
	if p.Team == nil || p.Team.RatePerMin <= 0 || n <= 0 {
		return
	}
	b := teamBucket(p.Team.ID)
	for i := 0; i < n; i++ {
		a.rate[b] = append(a.rate[b], now)
	}
}

// teamHeadroomLocked is what the team's rate limit leaves (requests in the window and reserved uses taken off);
// the largest int when the key has no team rate limit.
func (a *Authenticator) teamHeadroomLocked(p *Principal, now time.Time) int {
	if p.Team == nil || p.Team.RatePerMin <= 0 {
		return int(^uint(0) >> 1)
	}
	b := teamBucket(p.Team.ID)
	q := pruneRate(a.rate[b], now)
	a.rate[b] = q
	return max(p.Team.RatePerMin-len(q)-a.outstandingLocked(b, now), 0)
}

// sharedReserveLocked holds a ticket's allowance against the limits p shares with other keys: its team's rate limit
// and its account's limits.
func (a *Authenticator) sharedReserveLocked(p *Principal, jti string, al *allowance) {
	hold := func(b string) {
		if a.outstanding[b] == nil {
			a.outstanding[b] = map[string]*allowance{}
		}
		a.outstanding[b][jti] = al
	}
	if p.Team != nil && p.Team.RatePerMin > 0 {
		hold(teamBucket(p.Team.ID))
	}
	if p.AccountRatePerMin > 0 || p.AccountDailyQuota > 0 {
		hold(p.accountBucket())
	}
}

func (a *Authenticator) sharedReleaseLocked(p *Principal, jti string) {
	if p.Team != nil {
		delete(a.outstanding[teamBucket(p.Team.ID)], jti)
	}
	delete(a.outstanding[p.accountBucket()], jti)
}

// RecordTokens counts n tokens a node reported for one of p's requests against p's and its team's token limits.
func (a *Authenticator) RecordTokens(p *Principal, n int64) {
	if p == nil || p.Kind == KindAdmin || n <= 0 {
		return
	}
	now := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.tokens) > 10000 {
		a.tokens = map[string][]tokenUse{}
	}
	if p.TPMLimit > 0 {
		a.tokens[p.Name] = append(a.tokens[p.Name], tokenUse{now, n})
	}
	if p.Team != nil && p.Team.TPMLimit > 0 {
		b := teamBucket(p.Team.ID)
		a.tokens[b] = append(a.tokens[b], tokenUse{now, n})
	}
}

// TokensLastMinute returns the tokens counted for key name in the last minute (dashboards, tests).
func (a *Authenticator) TokensLastMinute(name string) int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	n, _ := a.tokensLocked(name, a.now())
	return n
}
