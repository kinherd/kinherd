// SPDX-License-Identifier: Apache-2.0

// Package auth turns an Authorization header into a Principal (the admin key from the config, or a virtual key from
// the store) and enforces each key's model scopes, per-minute rate limit and daily request quota.
package auth

import (
	"crypto/sha256"
	"crypto/subtle"
	"path"
	"strings"
	"sync"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/store"
)

// KindAdmin is the principal kind of the configured admin key.
const KindAdmin = "admin"

// Principal is an authenticated caller.
type Principal struct {
	KeyID      int64
	Name       string
	Kind       string // admin, operator, client or node
	Scopes     []string
	RatePerMin int // the key's own; 0 = none (admin, or only the account's below holds)
	DailyQuota int // the key's own; 0 = none
	// Marketplace.
	Owner    int64          // owning account (store.HomeOwner for the admin key)
	Routing  string         // client keys: cheapest | fastest | balanced
	MaxPrice *credits.Micro // client keys: default price ceiling per request (nil = none)
	Reach    string         // own (default) | market: whether requests may run on other owners' nodes
	Local    bool           // local only: served only on paths that never leave the owner's LAN (docs/SERVER.md)
	Shared   bool           // may also run on devices shared with the owner in trusted groups (docs/GROUPS.md)
	// Budgets and teams (limits.go): the key's token-per-minute limit and its team (nil = none). Spend caps are
	// enforced by the store when credits are reserved.
	TPMLimit int
	Team     *store.Team
	// Accounts: the account's limits over all its keys together (0 = none), so revoking a key and creating
	// another does not reset them.
	AccountRatePerMin int
	AccountDailyQuota int
	// AccountMonthlyBytes caps the bytes relayed for the account's client keys per UTC month; AccountMaxInFlight
	// its requests running at once (caps.go). 0 = none.
	AccountMonthlyBytes int64
	AccountMaxInFlight  int
}

func (p *Principal) accountBucket() string { return "@owner:" + itoa(int(p.Owner)) }

// accountHeadroomLocked is what the account's shared limits leave, reserved ticket uses of all its keys taken off
// (limited=false when it has none).
func (a *Authenticator) accountHeadroomLocked(p *Principal, now time.Time) (int, bool) {
	if p.AccountRatePerMin <= 0 && p.AccountDailyQuota <= 0 {
		return 0, false
	}
	b := p.accountBucket()
	h := int(^uint(0) >> 1)
	if p.AccountRatePerMin > 0 {
		q := pruneRate(a.rate[b], now)
		a.rate[b] = q
		h = min(h, max(p.AccountRatePerMin-len(q), 0))
	}
	if p.AccountDailyQuota > 0 {
		h = min(h, int(max(int64(p.AccountDailyQuota)-a.accountDayLocked(p, now).n, 0)))
	}
	return max(h-a.outstandingLocked(b, now), 0), true
}

func (a *Authenticator) accountDayLocked(p *Principal, now time.Time) *dayCount {
	b, day := p.accountBucket(), store.Day(now)
	dc := a.quota[b]
	if dc == nil || dc.day != day {
		n, _ := a.st.OwnerRequestsOnDay(p.Owner, day) // survives restarts
		dc = &dayCount{day: day, n: n}
		a.quota[b] = dc
	}
	return dc
}

// accountCountLocked counts n requests against the account's rate limit.
func (a *Authenticator) accountCountLocked(p *Principal, now time.Time, n int) {
	if p.AccountRatePerMin <= 0 {
		return
	}
	b := p.accountBucket()
	for i := 0; i < n; i++ {
		a.rate[b] = append(a.rate[b], now)
	}
}

// readDaysLocked reads the day of p and of its account from the store unless that is done. It comes before a request is
// counted here and before the store gets it: read later, the day would have the request twice, or miss it while the
// store still queues it. Without a quota too: one may be set later.
func (a *Authenticator) readDaysLocked(p *Principal, now time.Time) {
	a.dayLocked(p.Name, now)
	if p.Kind == store.KindClient {
		a.accountDayLocked(p, now)
	}
}

// countDaysLocked counts n requests made at t for p and its account, unless t is in another day than the one that was
// read: the store has them in theirs.
func (a *Authenticator) countDaysLocked(p *Principal, t time.Time, n int) {
	count := func(b string) {
		if dc := a.quota[b]; dc != nil && dc.day == store.Day(t) {
			dc.n += int64(n)
		}
	}
	count(p.Name)
	if p.Kind == store.KindClient {
		count(p.accountBucket())
	}
}

// Allows reports whether the key may use model id. Scopes are globs ("*", "clip-*", "mobilenet-v?-int8").
func (p *Principal) Allows(id string) bool {
	if p.Kind == KindAdmin {
		return true
	}
	if !p.Team.AllowsModel(id) { // effective access = key scopes ∩ team allow-list
		return false
	}
	for _, s := range p.Scopes {
		if s == "*" || s == id {
			return true
		}
		if ok, _ := path.Match(s, id); ok {
			return true
		}
	}
	return false
}

// Authenticator resolves keys. Lookups are cached for a few seconds; Invalidate drops the cache (after a revoke).
type Authenticator struct {
	st          *store.Store
	pepper      string
	adminDigest []byte
	operators   []operatorDigest // operator keys (operator.go), guarded by mu
	defaultRate int
	now         func() time.Time

	mu    sync.Mutex
	cache map[string]cached
	gen   uint64 // raised by Invalidate: a lookup that began before is not cached
	rate  map[string][]time.Time
	quota map[string]*dayCount
	bytes map[int64]*monthCount // relayed bytes per account and UTC month (caps.go)
	busy  map[int64]int         // requests in flight per account (caps.go)
	// outstanding: uses of multi-use direct tickets issued but not reported yet, per key name and jti. They
	// count against the key's headroom until reported (then they are consumed) or until the ticket expires.
	outstanding map[string]map[string]*allowance
	tokens      map[string][]tokenUse // reported tokens per key name / team bucket, last minute (limits.go)
}

type allowance struct {
	left int
	exp  time.Time
}

type cached struct {
	p   *Principal
	exp time.Time
}

type dayCount struct {
	day string
	n   int64
}

const cacheTTL = 5 * time.Second

// New builds an authenticator. adminKey may be empty (no admin access).
func New(st *store.Store, pepper, adminKey string, defaultRate int) *Authenticator {
	a := &Authenticator{st: st, pepper: pepper, defaultRate: defaultRate, now: time.Now,
		cache: map[string]cached{}, rate: map[string][]time.Time{}, quota: map[string]*dayCount{}, bytes: map[int64]*monthCount{}, busy: map[int64]int{},
		outstanding: map[string]map[string]*allowance{}, tokens: map[string][]tokenUse{}}
	if adminKey != "" {
		d := sha256.Sum256([]byte(adminKey))
		a.adminDigest = d[:]
	}
	return a
}

// SetClock replaces the time source (tests).
func (a *Authenticator) SetClock(f func() time.Time) { a.now = f }

// HasAdmin reports whether an admin key is configured.
func (a *Authenticator) HasAdmin() bool { return a.adminDigest != nil }

// Bearer extracts the token of "Bearer <token>" (scheme case-insensitive); "" when absent.
func Bearer(h string) string {
	if len(h) < 7 || !strings.EqualFold(h[:7], "bearer ") {
		return ""
	}
	return strings.TrimSpace(h[7:])
}

// IsAdminKey compares a secret with the admin key in constant time.
func (a *Authenticator) IsAdminKey(secret string) bool {
	if a.adminDigest == nil || secret == "" {
		return false
	}
	d := sha256.Sum256([]byte(secret))
	return subtle.ConstantTimeCompare(d[:], a.adminDigest) == 1
}

// Authenticate resolves a bearer token; nil when missing or invalid.
func (a *Authenticator) Authenticate(token string) *Principal {
	if token == "" || len(token) > 256 {
		return nil
	}
	if a.IsAdminKey(token) {
		return &Principal{Name: "admin", Kind: KindAdmin, Scopes: []string{"*"}, Owner: store.HomeOwner, Routing: store.RoutingBalanced}
	}
	if p := a.operator(token); p != nil {
		return p
	}
	h := store.Hash(a.pepper, token)
	now := a.now()
	a.mu.Lock()
	if c, ok := a.cache[h]; ok && now.Before(c.exp) {
		a.mu.Unlock()
		return c.p
	}
	gen := a.gen
	a.mu.Unlock()
	k, err := a.st.KeyByHash(h)
	var p *Principal
	if err == nil {
		p = a.PrincipalOfKey(k)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.gen != gen { // the key may have been revoked or changed since it was read
		return p
	}
	if len(a.cache) > 10000 {
		a.cache = map[string]cached{}
	}
	a.cache[h] = cached{p, now.Add(cacheTTL)}
	return p
}

// Invalidate forgets cached lookups and those still running, so a revoked key stops working immediately.
func (a *Authenticator) Invalidate() {
	a.mu.Lock()
	a.gen++
	a.cache = map[string]cached{}
	a.mu.Unlock()
}

// Denial explains why a request was refused by Admit.
type Denial struct {
	Code       apierr.Code
	Message    string
	RetryAfter int
	Scope      string // which limit refused: ScopeKey (the key's own) or ScopeAccount (all the account's keys)
	Cap        string // a cap that emits quota.reached: CapDailyQuota, CapMonthlyBytes, CapMaxInFlight; "" otherwise
}

// Denial scopes.
const (
	ScopeKey     = "key"
	ScopeAccount = "account"
)

// Admit counts one request against p's rate limit (sliding one-minute window) and daily quota (UTC day). It
// returns nil when the request may proceed; a refused request is not counted against either, here or in the number the
// store gives the next start of the hub. A daily quota counts as used up (Cap) only by requests made: uses reserved for
// direct tickets hold requests back for as long as the tickets live.
func (a *Authenticator) Admit(p *Principal) *Denial {
	if p.Kind == KindAdmin || p.Kind == KindOperator {
		return nil
	}
	now := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.readDaysLocked(p, now)
	d := a.admitLocked(p, now)
	if d != nil {
		a.st.RecordRefused(p.Name, p.Owner, now)
	}
	return d
}

func (a *Authenticator) admitLocked(p *Principal, now time.Time) *Denial {
	if d := a.limitsDenialLocked(p, now); d != nil { // team rate limit, key and team token limits (limits.go)
		return d
	}
	out := 0 // uses reserved by issued, unreported tickets count as requests already made
	if p.RatePerMin > 0 || p.DailyQuota > 0 {
		out = a.outstandingLocked(p.Name, now)
	}
	if p.RatePerMin > 0 {
		q := a.rate[p.Name]
		cut := 0
		for cut < len(q) && now.Sub(q[cut]) >= time.Minute {
			cut++
		}
		q = q[cut:]
		if len(q)+out >= p.RatePerMin {
			a.rate[p.Name] = q
			wait := time.Minute // only reserved ticket uses: they free up when reported or when the ticket expires
			if len(q) > 0 {
				wait = time.Minute - now.Sub(q[0])
			}
			return &Denial{apierr.RateLimited, "rate limit of " + itoa(p.RatePerMin) + " requests/min exceeded", int((wait + time.Second - 1) / time.Second), ScopeKey, ""}
		}
		a.rate[p.Name] = q
	}
	if p.DailyQuota > 0 {
		dc := a.dayLocked(p.Name, now)
		if dc.n >= int64(p.DailyQuota) {
			return &Denial{apierr.QuotaExceeded, "daily quota of " + itoa(p.DailyQuota) + " requests used up; resets at 00:00 UTC", untilMidnight(now), ScopeKey, CapDailyQuota}
		}
		if dc.n+int64(out) >= int64(p.DailyQuota) {
			return a.reservedDenialLocked(p.Name, "the daily quota", p.DailyQuota, ScopeKey, now)
		}
	}
	if h, limited := a.accountHeadroomLocked(p, now); limited && h <= 0 {
		b := p.accountBucket()
		if p.AccountDailyQuota > 0 && a.accountDayLocked(p, now).n >= int64(p.AccountDailyQuota) {
			return &Denial{apierr.QuotaExceeded, "the account's daily quota of " + itoa(p.AccountDailyQuota) + " requests is used up; resets at 00:00 UTC", untilMidnight(now), ScopeAccount, CapDailyQuota}
		}
		if p.AccountRatePerMin > 0 && len(a.rate[b])+a.outstandingLocked(b, now) >= p.AccountRatePerMin {
			return &Denial{apierr.RateLimited, "the account's rate limit of " + itoa(p.AccountRatePerMin) + " requests/min is exceeded", seconds(a.freesInLocked(b, now)), ScopeAccount, ""}
		}
		return a.reservedDenialLocked(b, "the account's daily quota", p.AccountDailyQuota, ScopeAccount, now)
	}
	if d := a.monthlyBytesDenialLocked(p, now); d != nil { // caps.go
		return d
	}
	if d := a.busyDenialLocked(p); d != nil { // caps.go
		return d
	}
	// Every check passed: only now does the request count, so a refused request takes neither a rate slot nor
	// quota (reserved ticket uses were counted above via out, and are not recorded here).
	if p.RatePerMin > 0 {
		a.rate[p.Name] = append(a.rate[p.Name], now)
	}
	a.countDaysLocked(p, now, 1)
	a.teamCountLocked(p, now, 1)
	a.accountCountLocked(p, now, 1)
	return nil
}

// reservedDenialLocked refuses because uses reserved for direct tickets take what is left of bucket b's daily quota. The
// quota is not used up: there is room again when a ticket expires with uses left.
func (a *Authenticator) reservedDenialLocked(b, quota string, limit int, scope string, now time.Time) *Denial {
	return &Denial{apierr.RateLimited, "what is left of " + quota + " of " + itoa(limit) + " requests is reserved for direct tickets; try again when they have expired",
		seconds(a.ticketEndsInLocked(b, now)), scope, ""}
}

// untilMidnight is the Retry-After of a used-up daily quota.
func untilMidnight(now time.Time) int {
	return int(now.UTC().Truncate(24*time.Hour).Add(24*time.Hour).Sub(now).Seconds()) + 1
}

// Charge counts up to n more requests against p's rate limit and daily quota (after Admit admitted the call that
// asks) and returns how many fit (0 … n). Used to charge one request per direct ticket beyond the first.
func (a *Authenticator) Charge(p *Principal, n int) int {
	if n <= 0 {
		return 0
	}
	if p.Kind == KindAdmin {
		return n
	}
	now := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	granted := n
	if p.RatePerMin > 0 {
		q := a.rate[p.Name]
		cut := 0
		for cut < len(q) && now.Sub(q[cut]) >= time.Minute {
			cut++
		}
		q = q[cut:]
		granted = min(granted, max(p.RatePerMin-len(q), 0))
		a.rate[p.Name] = q
	}
	granted = min(granted, a.teamHeadroomLocked(p, now))
	if h, limited := a.accountHeadroomLocked(p, now); limited {
		granted = min(granted, h)
	}
	if p.DailyQuota > 0 {
		granted = min(granted, int(max(int64(p.DailyQuota)-a.dayLocked(p.Name, now).n, 0)))
	}
	if p.RatePerMin > 0 {
		for i := 0; i < granted; i++ {
			a.rate[p.Name] = append(a.rate[p.Name], now)
		}
	}
	a.countDaysLocked(p, now, granted)
	a.teamCountLocked(p, now, granted)
	a.accountCountLocked(p, now, granted)
	return granted
}

// Headroom returns how many more requests p's rate limit and daily quota allow right now, without counting any
// (at most limit; limit when p has no limits). Uses reserved for issued, unreported tickets are taken off.
func (a *Authenticator) Headroom(p *Principal, limit int) int {
	if p.Kind == KindAdmin || limit <= 0 {
		return max(limit, 0)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	h, limited := a.headroomLocked(p, a.now())
	if !limited {
		return limit
	}
	return min(h, limit)
}

// headroomLocked is what the rate limit and quota leave minus outstanding ticket uses; limited is false when p
// has neither.
func (a *Authenticator) headroomLocked(p *Principal, now time.Time) (int, bool) {
	h, limited := int(^uint(0)>>1), false
	if p.RatePerMin > 0 {
		n := 0
		for _, t := range a.rate[p.Name] {
			if now.Sub(t) < time.Minute {
				n++
			}
		}
		h, limited = min(h, p.RatePerMin-n), true
	}
	if p.DailyQuota > 0 {
		dc := a.dayLocked(p.Name, now)
		h, limited = min(h, int(int64(p.DailyQuota)-dc.n)), true
	}
	if limited {
		h = max(h-a.outstandingLocked(p.Name, now), 0)
	}
	if p.Team != nil && p.Team.RatePerMin > 0 { // the team's headroom already takes off its own outstanding uses
		h, limited = min(h, a.teamHeadroomLocked(p, now)), true
	}
	if ah, al := a.accountHeadroomLocked(p, now); al {
		h, limited = min(h, ah), true
	}
	return h, limited
}

func (a *Authenticator) outstandingLocked(name string, now time.Time) int {
	n := 0
	for jti, al := range a.outstanding[name] {
		if now.After(al.exp) {
			delete(a.outstanding[name], jti)
			continue
		}
		n += al.left
	}
	return n
}

// ReserveUses atomically sizes and reserves the uses of the tickets jtis of one route call, held against the limits
// of p, its team and its account until each use is reported (UseReported, Release) or the ticket expires at exp. Each
// ticket gets min(limit, headroom / (2 × len(jtis))) uses, but at least 1 while the headroom covers one per ticket: a
// route call never reserves more than half of what is left, so a client that drops a ticket early and asks
// again (or a second client of the key) still gets direct tickets while the first ones' unreported uses are
// held. It returns the uses per ticket (0: nothing reserved). Keys without limits get limit and reserve nothing.
func (a *Authenticator) ReserveUses(p *Principal, limit int, jtis []string, exp time.Time) int {
	if len(jtis) == 0 || limit <= 0 {
		return 0
	}
	if p.Kind == KindAdmin {
		return limit
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	h, limited := a.headroomLocked(p, a.now())
	if !limited {
		return limit
	}
	per := min(limit, max(h/(2*len(jtis)), min(1, h/len(jtis))))
	if per < 1 {
		return 0
	}
	if a.outstanding[p.Name] == nil {
		if len(a.outstanding) > 10000 {
			a.outstanding = map[string]map[string]*allowance{}
		}
		a.outstanding[p.Name] = map[string]*allowance{}
	}
	for _, j := range jtis {
		al := &allowance{left: per, exp: exp}
		a.outstanding[p.Name][j] = al
		a.sharedReserveLocked(p, j, al) // the same allowance also counts against the team's and the account's limits
	}
	return per
}

// SetUses lowers the reservation of ticket jti to n uses (0 releases it: the ticket was not issued).
func (a *Authenticator) SetUses(p *Principal, jti string, n int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if al := a.outstanding[p.Name][jti]; al != nil {
		if n <= 0 {
			delete(a.outstanding[p.Name], jti)
			a.sharedReleaseLocked(p, jti)
		} else {
			al.left = min(al.left, n)
		}
	}
}

// Release gives back one reserved use of ticket jti without counting a request (a use the node reported without
// a valid buyer receipt: never charged, not counted against the quota).
func (a *Authenticator) Release(p *Principal, jti string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.releaseLocked(p, jti)
}

func (a *Authenticator) releaseLocked(p *Principal, jti string) {
	if al := a.outstanding[p.Name][jti]; al != nil {
		al.left--
		if al.left <= 0 {
			delete(a.outstanding[p.Name], jti)
			a.sharedReleaseLocked(p, jti)
		}
	}
}

// RetryAfter is how long until the headroom of p, its team or its account grows by at least one request: the oldest
// request in a rate window leaving it or the earliest reserved ticket expiring, whichever comes first (0: unknown or
// no limits; the daily quota resets at 00:00 UTC).
func (a *Authenticator) RetryAfter(p *Principal) time.Duration {
	if p.Kind == KindAdmin {
		return 0
	}
	now := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	buckets := []string{p.Name, p.accountBucket()}
	if p.Team != nil {
		buckets = append(buckets, teamBucket(p.Team.ID))
	}
	var best time.Duration
	for _, b := range buckets {
		best = sooner(best, a.freesInLocked(b, now))
	}
	return best
}

// freesInLocked is how long until the oldest request in b's rate window leaves it or the earliest ticket that holds uses
// of b expires, whichever comes first (0: neither).
func (a *Authenticator) freesInLocked(b string, now time.Time) time.Duration {
	best := a.ticketEndsInLocked(b, now)
	for _, t := range a.rate[b] {
		if d := time.Minute - now.Sub(t); d > 0 {
			return sooner(best, d) // the window is in time order: the first live entry leaves first
		}
	}
	return best
}

func (a *Authenticator) ticketEndsInLocked(b string, now time.Time) (best time.Duration) {
	for _, al := range a.outstanding[b] {
		best = sooner(best, al.exp.Sub(now))
	}
	return best
}

// sooner is the shorter of two waits; one that is not positive is none.
func sooner(a, b time.Duration) time.Duration {
	if b <= 0 || a > 0 && a < b {
		return a
	}
	return b
}

// seconds is a Retry-After: d in whole seconds, rounded up, at least 1.
func seconds(d time.Duration) int { return max(int((d+time.Second-1)/time.Second), 1) }

// UseReported turns one reserved use of ticket jti, made at t, into a counted request (Consume). Call it before the store
// gets the use (readDaysLocked).
func (a *Authenticator) UseReported(p *Principal, jti string, t time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.releaseLocked(p, jti)
	a.consumeLocked(p, t, 1)
}

// Consume counts n requests that already happened (reported direct uses) against the limits of p, its team and its
// account, without refusing any: they were bounded when the ticket was issued.
func (a *Authenticator) Consume(p *Principal, n int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.consumeLocked(p, a.now(), n)
}

func (a *Authenticator) consumeLocked(p *Principal, t time.Time, n int) {
	if p.Kind == KindAdmin || n <= 0 {
		return
	}
	now := a.now()
	a.readDaysLocked(p, now)
	if p.RatePerMin > 0 {
		for i := 0; i < n; i++ {
			a.rate[p.Name] = append(a.rate[p.Name], now)
		}
	}
	a.countDaysLocked(p, t, n)
	a.teamCountLocked(p, now, n)
	a.accountCountLocked(p, now, n)
}

func (a *Authenticator) dayLocked(name string, now time.Time) *dayCount {
	day := store.Day(now)
	dc := a.quota[name]
	if dc == nil || dc.day != day {
		c, _ := a.st.RequestsOnDay(name, day) // survives restarts
		dc = &dayCount{day: day, n: c}
		a.quota[name] = dc
	}
	return dc
}

// PrincipalOf builds the principal of key id as Authenticate would (for usage reported by nodes); nil when the
// key is gone.
func (a *Authenticator) PrincipalOf(id int64) *Principal {
	k, err := a.st.KeyByID(id)
	if err != nil {
		return nil
	}
	return a.PrincipalOfKey(k)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
