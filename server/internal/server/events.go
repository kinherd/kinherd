// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"strconv"
	"sync"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/internal/webhook"
)

// Event types (docs/SERVER.md, "Events and webhooks"). Payloads carry ids, counts and timestamps only.
const (
	EventUsageDaily      = "usage.daily"
	EventAccountCreated  = "account.created"
	EventAccountDisabled = "account.disabled"
	EventAccountEnabled  = "account.enabled"
	EventAccountDeleted  = "account.deleted"
	EventNodePaired      = "node.paired"
	EventNodeRemoved     = "node.removed"
	EventQuotaReached    = "quota.reached"
)

// Event payloads ("data").
type (
	usageDailyData struct {
		Day            string `json:"day"`
		Requests       int64  `json:"requests"`
		Errors         int64  `json:"errors"`
		Relayed        int64  `json:"relayed"`
		Routes         int64  `json:"routes"`
		Tickets        int64  `json:"tickets"`
		Direct         int64  `json:"direct"`
		DirectErrors   int64  `json:"directErrors"`
		BytesIn        int64  `json:"bytesIn"`
		BytesOut       int64  `json:"bytesOut"`
		DirectBytesIn  int64  `json:"directBytesIn"`
		DirectBytesOut int64  `json:"directBytesOut"`
		Nodes          int    `json:"nodes"`
	}
	accountData struct {
		Account int64 `json:"account"`
		Keys    *int  `json:"keys,omitempty"`   // disabled/enabled: keys turned off or on; deleted: keys revoked
		Invite  int64 `json:"invite,omitempty"` // created: the id of the invite that admitted the account (never its code)
	}
	nodeData struct {
		Node  int64 `json:"node"`  // the node's key id
		Nodes int   `json:"nodes"` // the owner's paired nodes after the change
	}
	quotaData struct {
		Cap      string     `json:"cap"`   // dailyQuota | budget | monthlyBytes | maxInFlight
		Scope    string     `json:"scope"` // key | account | team
		ID       int64      `json:"id"`    // the key, owner or team id
		Limit    any        `json:"limit"` // requests (dailyQuota) or credits (budget)
		ResetsAt *time.Time `json:"resetsAt,omitempty"`
	}
)

// Delivery parameters.
const (
	eventsInFlight    = 4
	eventsBatch       = 50
	eventsMaxAttempts = 12               // about 12 hours of retries with the default back-off
	eventsMaxBackoff  = 4 * time.Hour    // the back-off doubles from eventer.backoff up to this
	eventsUsageGrace  = 15 * time.Minute // usage.daily for day D is emitted this long after D ends (late direct reports)
	eventsCatchUpDays = 31               // at most this many closed days are emitted after a long downtime
	metaUsageThrough  = "events.usageDailyThrough"
)

// eventer records events in the outbox and delivers them to the signed webhook (events.webhook). Delivery reuses
// the webhook package of the budget alerts: https only, the SSRF guard on the URL and at connect time (lifted
// for this URL alone by events.webhook.allowPrivate, never for account alert webhooks), at
// most eventsInFlight deliveries at once; retries are scheduled in the outbox so they survive a restart.
type eventer struct {
	s            *Server
	url          string
	key          []byte
	allowPrivate bool
	client       *http.Client
	wake         chan struct{}
	sem          chan struct{}
	mu           sync.Mutex
	inflight     map[int64]bool
	seen         map[string]bool // derived ids recorded by this process (quota.reached is checked on every refusal)
	backoff      time.Duration   // first retry delay (guarded by mu)
	poll         time.Duration   // how often closed days and pruning are looked at
	now          func() time.Time
}

func (e *eventer) firstBackoff() time.Duration {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.backoff
}

func newEventer(s *Server) *eventer {
	w := s.cfg.Events.Webhook
	e := &eventer{s: s, url: w.URL, key: w.Secret, allowPrivate: s.cfg.Alerts.AllowPrivateWebhooks || w.AllowPrivate, wake: make(chan struct{}, 1),
		sem: make(chan struct{}, eventsInFlight), inflight: map[int64]bool{}, seen: map[string]bool{}, backoff: 30 * time.Second, poll: 30 * time.Second, now: time.Now}
	e.client = webhook.Client(e.allowPrivate)
	if e.url != "" && len(e.key) == 0 {
		slog.Error("events webhook disabled: no signing secret")
		e.url = ""
	}
	return e
}

// emit records an event and wakes the deliverer. It reports whether the event is in the outbox. A failure is logged and
// stops nothing: the action that caused the event has already happened.
func (s *Server) emit(id, typ string, owner int64, data any) bool {
	if s.events == nil {
		return false
	}
	if id == "" {
		id = store.RandomEventID()
	}
	if _, err := s.st.AddEvent(id, typ, owner, s.events.now(), data); err != nil {
		slog.Error("recording an event failed", "type", typ, "owner", owner, "err", err)
		return false
	}
	s.events.nudge()
	return true
}

func (e *eventer) nudge() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

func (e *eventer) run(ctx context.Context) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	lastPrune := time.Time{}
	for {
		now := e.now()
		e.usageDaily(now)
		if now.Sub(lastPrune) >= time.Hour {
			if n, err := e.s.st.PruneEvents(e.s.cfg.Events.RetentionDays, now); err == nil && n > 0 {
				slog.Info("events pruned", "rows", n, "retentionDays", e.s.cfg.Events.RetentionDays)
			}
			lastPrune = now
		}
		wait := e.poll
		if e.dispatch(ctx) { // after a failed read the events stay due: pause would not wait at all
			wait = e.pause()
		}
		timer.Reset(wait)
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-e.wake:
			if !timer.Stop() {
				<-timer.C
			}
		}
	}
}

// pause is how long run sleeps: until the next scheduled retry, at most the poll interval. An event that is still due
// while a delivery runs is that delivery's own or waits for a free slot; the end of every delivery wakes run. So a retry
// of another event that falls due while one delivery hangs waits for its end, one delivery's time limit at most.
func (e *eventer) pause() time.Duration {
	next, ok := e.s.st.NextEventDue()
	if !ok || e.url == "" {
		return e.poll
	}
	e.mu.Lock()
	delivering := len(e.inflight) > 0
	e.mu.Unlock()
	wait := time.Until(next)
	if delivering && wait <= 0 {
		return e.poll
	}
	return min(max(wait, 10*time.Millisecond), e.poll)
}

// usageDaily emits one usage.daily per owner for every UTC day that closed (plus the grace) since the last run.
// The event id derives from the owner and the day, so a repeat after a crash records nothing new.
func (e *eventer) usageDaily(now time.Time) {
	last := now.Add(-eventsUsageGrace).UTC().Truncate(24 * time.Hour).Add(-24 * time.Hour) // the newest closed day
	through, err := time.Parse("2006-01-02", e.s.st.Meta(metaUsageThrough))
	if err != nil || through.Before(last.AddDate(0, 0, -eventsCatchUpDays)) {
		through = last.AddDate(0, 0, -1)
		if err == nil {
			through = last.AddDate(0, 0, -eventsCatchUpDays)
		}
	}
	for d := through.AddDate(0, 0, 1); !d.After(last); d = d.AddDate(0, 0, 1) {
		day := store.Day(d)
		us, err := e.s.st.OwnerUsageSince(day, day, store.AllOwners)
		if err != nil {
			slog.Warn("usage.daily: reading usage failed", "day", day, "err", err)
			return
		}
		for _, u := range us {
			nodes, _ := e.s.st.ActiveKeyCount(u.Owner, store.KindNode)
			data := usageDailyData{Day: day, Requests: u.Requests, Errors: u.Errors, Relayed: u.Relayed(), Routes: u.Routes, Tickets: u.Tickets,
				Direct: u.Direct, DirectErrors: u.DirectErrors, BytesIn: u.BytesIn, BytesOut: u.BytesOut, DirectBytesIn: u.DirectBytesIn,
				DirectBytesOut: u.DirectBytesOut, Nodes: nodes}
			if _, err := e.s.st.AddEvent(store.DerivedEventID(EventUsageDaily, strconv.FormatInt(u.Owner, 10), day), EventUsageDaily, u.Owner, now, data); err != nil {
				slog.Warn("usage.daily: recording failed", "day", day, "owner", u.Owner, "err", err)
				return
			}
		}
		if err := e.s.st.SetMeta(metaUsageThrough, day); err != nil {
			return
		}
	}
}

// dispatch starts deliveries of due events while delivery slots are free. It reports false when the outbox could not be
// read.
func (e *eventer) dispatch(ctx context.Context) bool {
	if e.url == "" {
		return true
	}
	// What is under way is noted before the outbox is read. A delivery that ends in between has stored its outcome, but
	// the row just read may still be the one from before it; its end wakes the loop again.
	e.mu.Lock()
	running := maps.Clone(e.inflight)
	e.mu.Unlock()
	due, err := e.s.st.DueEvents(e.now(), eventsBatch)
	if err != nil {
		slog.Warn("events: reading the outbox failed", "err", err)
		return false
	}
	for _, ev := range due {
		if running[ev.Seq] {
			continue
		}
		select {
		case e.sem <- struct{}{}:
		default:
			return true // all slots busy: the rest waits for the next round
		}
		e.mu.Lock()
		e.inflight[ev.Seq] = true
		e.mu.Unlock()
		e.s.goBG(func() {
			defer func() {
				e.mu.Lock()
				delete(e.inflight, ev.Seq)
				e.mu.Unlock()
				<-e.sem
				e.nudge()
			}()
			e.deliver(ctx, ev)
		})
	}
	return true
}

// sign is the Standard Webhooks signature: base64 HMAC-SHA256 over "<id>.<timestamp>.<body>", as "v1,<sig>".
func sign(key []byte, id string, ts int64, body []byte) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(id + "." + strconv.FormatInt(ts, 10) + "."))
	m.Write(body)
	return "v1," + base64.StdEncoding.EncodeToString(m.Sum(nil))
}

// deliver makes one attempt and records its outcome: delivered, a retry with back-off, or failed for good.
func (e *eventer) deliver(ctx context.Context, ev store.OutboxEvent) {
	status, err := e.post(ctx, ev)
	now := e.now()
	delivered := err == nil && status >= 200 && status < 300
	if !delivered && ctx.Err() != nil {
		return // shutting down: the row stays due and is sent again after the restart
	}
	retryable := err != nil || status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= 500
	var stored error
	switch {
	case delivered:
		stored = e.s.st.EventDelivered(ev.Seq, status, now)
	case !retryable || ev.Attempts+1 >= eventsMaxAttempts:
		stored = e.s.st.EventFailed(ev.Seq, status, now)
		slog.Warn("event webhook failed", "host", webhook.HostOf(e.url), "event", ev.ID, "type", ev.Type, "status", status, "attempts", ev.Attempts+1, "err", webhook.ErrString(err))
	default:
		delay := e.firstBackoff() << min(ev.Attempts, 20)
		if delay > eventsMaxBackoff || delay <= 0 {
			delay = eventsMaxBackoff
		}
		stored = e.s.st.EventRetry(ev.Seq, status, now.Add(delay))
		slog.Info("event webhook will retry", "host", webhook.HostOf(e.url), "event", ev.ID, "status", status, "in", delay.String(), "err", webhook.ErrString(err))
	}
	if stored == nil {
		return
	}
	// The row is still due. Without a pause the receiver would get the event again as fast as the two sides can go; the
	// delivery slot stays taken meanwhile, so a full disk slows all deliveries down.
	slog.Error("events: storing the outcome of a delivery failed, the event will be sent again", "event", ev.ID, "err", stored)
	again := time.NewTimer(e.firstBackoff())
	defer again.Stop()
	select {
	case <-ctx.Done():
	case <-again.C:
	}
}

func (e *eventer) post(ctx context.Context, ev store.OutboxEvent) (int, error) {
	if err := webhook.Validate(ctx, e.url, e.allowPrivate); err != nil {
		return 0, err
	}
	actx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(actx, http.MethodPost, e.url, bytes.NewReader(ev.Body))
	if err != nil {
		return 0, err
	}
	ts := e.now().Unix()
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "aigateway-events")
	req.Header.Set("Webhook-Id", ev.ID)
	req.Header.Set("Webhook-Timestamp", strconv.FormatInt(ts, 10))
	req.Header.Set("Webhook-Signature", sign(e.key, ev.ID, ts, ev.Body))
	resp, err := e.client.Do(req)
	if err != nil {
		return 0, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	resp.Body.Close()
	return resp.StatusCode, nil
}

// --- the actions that emit events ---

func (s *Server) accountEvent(typ string, owner, account int64, keys *int) {
	s.emit("", typ, owner, accountData{Account: account, Keys: keys})
}

// pairedNode reports whether key id is an active node key that is paired (approved), so its removal is an event.
func (s *Server) pairedNode(id int64) (store.Key, bool) {
	k, err := s.st.KeyByID(id)
	if err != nil || k.Kind != store.KindNode || k.RevokedAt != nil {
		return store.Key{}, false
	}
	st, err := s.st.ApprovalStatus(id)
	return k, err == nil && st == store.ApprovalApproved
}

func (s *Server) nodeEvent(typ string, k store.Key) {
	n, _ := s.st.ActiveKeyCount(k.Owner, store.KindNode)
	s.emit("", typ, k.Owner, nodeData{Node: k.ID, Nodes: n})
}

// nodePaired emits node.paired when key id is now a paired node.
func (s *Server) nodePaired(id int64) {
	if k, ok := s.pairedNode(id); ok {
		s.nodeEvent(EventNodePaired, k)
	}
}

// quotaReached emits quota.reached once per cap and window: the id derives from them. When it could not be stored, the
// next refusal tries again.
func (s *Server) quotaReached(owner int64, q quotaData, window string) {
	if s.events == nil {
		return
	}
	id := store.DerivedEventID(EventQuotaReached, strconv.FormatInt(owner, 10), q.Cap, q.Scope, strconv.FormatInt(q.ID, 10), window)
	e := s.events
	e.mu.Lock()
	if e.seen[id] {
		e.mu.Unlock()
		return
	}
	if len(e.seen) >= 10000 {
		e.seen = map[string]bool{}
	}
	e.seen[id] = true
	e.mu.Unlock()
	if !s.emit(id, EventQuotaReached, owner, q) {
		e.mu.Lock()
		delete(e.seen, id)
		e.mu.Unlock()
	}
}

// capReached is quota.reached for a request refused by a daily quota, the account's monthly relayed-bytes cap or
// its in-flight cap (once per window: the day, the month, the hour).
func (s *Server) capReached(p *auth.Principal, d *auth.Denial) {
	if d == nil || p == nil {
		return
	}
	now := time.Now().UTC()
	switch d.Cap {
	case auth.CapDailyQuota:
		reset := now.Truncate(24 * time.Hour).Add(24 * time.Hour)
		q := quotaData{Cap: auth.CapDailyQuota, Scope: "key", ID: p.KeyID, Limit: p.DailyQuota, ResetsAt: &reset}
		if d.Scope == auth.ScopeAccount {
			q.Scope, q.ID, q.Limit = "account", p.Owner, p.AccountDailyQuota
		}
		s.quotaReached(p.Owner, q, store.Day(now))
	case auth.CapMonthlyBytes:
		reset := auth.NextMonth(now)
		s.quotaReached(p.Owner, quotaData{Cap: auth.CapMonthlyBytes, Scope: "account", ID: p.Owner, Limit: p.AccountMonthlyBytes, ResetsAt: &reset}, auth.Month(now))
	case auth.CapMaxInFlight:
		s.quotaReached(p.Owner, quotaData{Cap: auth.CapMaxInFlight, Scope: "account", ID: p.Owner, Limit: p.AccountMaxInFlight}, now.Format("2006-01-02T15"))
	}
}

// budgetReached is quota.reached for a request refused by a key's or team's budget.
func (s *Server) budgetReached(owner int64, scope string, id int64, limit credits.Micro, resetAt *time.Time) {
	window := store.Day(time.Now())
	if resetAt != nil && !resetAt.IsZero() {
		window = resetAt.UTC().Format(time.RFC3339)
	} else {
		resetAt = nil
	}
	s.quotaReached(owner, quotaData{Cap: "budget", Scope: scope, ID: id, Limit: limit, ResetsAt: resetAt}, window)
}

// --- the pull feed ---

const maxEventsPage = 1000

type feedEvent struct {
	Seq      int64           `json:"seq"`
	Event    json.RawMessage `json:"event"`
	Delivery feedDelivery    `json:"delivery"`
}

type feedDelivery struct {
	State      string `json:"state"` // pending | delivered | failed
	Attempts   int    `json:"attempts"`
	LastStatus int    `json:"lastStatus,omitempty"`
}

// adminEvents answers GET /v1/admin/events?after=<cursor>&limit=&owner=: events with a cursor past after, oldest
// first, and the cursor to pass next time ("next", unchanged when there are none).
func (s *Server) adminEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		notAllowed(w, "GET", false)
		return
	}
	q := r.URL.Query()
	after := int64(0)
	if v := q.Get("after"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			apierr.Write(w, apierr.BadRequest, "after: a cursor from a previous answer")
			return
		}
		after = n
	}
	limit := 100
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxEventsPage {
			apierr.Write(w, apierr.BadRequest, "limit: 1..1000")
			return
		}
		limit = n
	}
	owner := store.AllOwners
	if v := q.Get("owner"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			apierr.Write(w, apierr.BadRequest, "owner: an owner id")
			return
		}
		owner = n
	}
	evs, err := s.st.EventsAfter(after, limit, owner)
	if err != nil {
		apierr.Write(w, apierr.Internal, "events query failed")
		return
	}
	out := make([]feedEvent, 0, len(evs))
	next := after
	for _, ev := range evs {
		out = append(out, feedEvent{Seq: ev.Seq, Event: ev.Body, Delivery: feedDelivery{State: ev.State(), Attempts: ev.Attempts, LastStatus: ev.LastStatus}})
		next = ev.Seq
	}
	writeJSON(w, 200, map[string]any{"events": out, "next": strconv.FormatInt(next, 10), "more": len(evs) == limit})
}
