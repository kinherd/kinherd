// SPDX-License-Identifier: Apache-2.0

package server

import (
	"crypto/hmac"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/seed"
)

// setBackoff changes the first retry delay.
func (e *eventer) setBackoff(d time.Duration) {
	e.mu.Lock()
	e.backoff = d
	e.mu.Unlock()
}

// The Standard Webhooks reference vector, and one with a plain-text secret (checked with openssl dgst -hmac).
func TestWebhookSignatureVectors(t *testing.T) {
	key, err := config.WebhookKey("whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw")
	if err != nil {
		t.Fatal(err)
	}
	if got := sign(key, "msg_p5jXN8AQM9LWM0D4loKWxJek", 1614265330, []byte(`{"test": 2432232314}`)); got != "v1,g0hM9SsE+OTPJTGt/tmIKtSyZlE3uFJELVlNIOLJ1OE=" {
		t.Fatalf("standard vector: %s", got)
	}
	key, _ = config.WebhookKey("0123456789abcdef0123456789abcdef")
	body := `{"id":"evt_1","type":"node.paired","timestamp":"2026-11-21T10:00:00Z","owner":2,"data":{"node":7,"nodes":1}}`
	if got := sign(key, "evt_1", 1763719200, []byte(body)); got != "v1,"+wantPlainSig {
		t.Fatalf("plain-secret vector: %s", got)
	}
	for _, bad := range []string{"short", "whsec_!!!", "whsec_" + "c2hvcnQ="} {
		if _, err := config.WebhookKey(bad); err == nil {
			t.Errorf("secret %q accepted", bad)
		}
	}
}

// wantPlainSig: printf '%s' 'evt_1.1763719200.<body>' | openssl dgst -sha256 -hmac 0123456789abcdef0123456789abcdef -binary | base64
const wantPlainSig = "uV84C8sS1i4CESMSmrnKLr5nYLDfpjp718oJApA6b04="

var testWebhookKey = []byte("0123456789abcdef0123456789abcdef")

type delivery struct {
	id, ts, sig string
	body        []byte
}

// eventSink is a webhook receiver that verifies signatures like a real one would.
type eventSink struct {
	mu    sync.Mutex
	got   []delivery
	fail  int  // answer 503 to this many requests first
	block bool // hold every request until the client gives up
	bad   int  // requests with a wrong signature
}

func (s *eventSink) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	d := delivery{id: r.Header.Get("Webhook-Id"), ts: r.Header.Get("Webhook-Timestamp"), sig: r.Header.Get("Webhook-Signature"), body: body}
	ts, _ := strconv.ParseInt(d.ts, 10, 64)
	s.mu.Lock()
	if !hmac.Equal([]byte(d.sig), []byte(sign(testWebhookKey, d.id, ts, body))) || time.Since(time.Unix(ts, 0)).Abs() > 5*time.Minute {
		s.bad++
	}
	if s.block {
		s.mu.Unlock()
		<-r.Context().Done()
		return
	}
	s.got = append(s.got, d)
	fail := s.fail > 0
	if fail {
		s.fail--
	}
	s.mu.Unlock()
	if fail {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *eventSink) deliveries() []delivery {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]delivery{}, s.got...)
}

func withWebhook(url string) func(*config.Config) {
	return func(c *config.Config) {
		c.Alerts.AllowPrivateWebhooks = true // the sink listens on 127.0.0.1
		c.Events.Webhook = config.EventsWebhook{URL: url, Secret: testWebhookKey}
	}
}

func outbox(t *testing.T, st *store.Store) []store.OutboxEvent {
	t.Helper()
	evs, err := st.EventsAfter(0, 1000, store.AllOwners)
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

// A failed delivery is retried with the same id and body; once delivered it is never sent again.
func TestEventWebhookRetryAndIdempotency(t *testing.T) {
	sink := &eventSink{fail: 2}
	hook := httptest.NewServer(sink)
	defer hook.Close()
	e := newEnv(t, withWebhook(hook.URL+"/hooks"))
	e.srv.events.setBackoff(20 * time.Millisecond)
	r := e.do("POST", "/v1/admin/keys", adminKey, []byte(`{"name":"tv","kind":"node"}`))
	if r.status != 201 {
		t.Fatalf("%d %s", r.status, r.body)
	}
	waitFor(t, "delivered after two failures", func() bool {
		evs := outbox(t, e.st)
		return len(evs) == 1 && evs[0].State() == store.EventDelivered
	})
	got := sink.deliveries()
	if len(got) != 3 || sink.bad != 0 {
		t.Fatalf("deliveries %d, bad signatures %d", len(got), sink.bad)
	}
	for _, d := range got[1:] {
		if d.id != got[0].id || string(d.body) != string(got[0].body) {
			t.Fatalf("a retry changed the event: %+v vs %+v", d, got[0])
		}
	}
	var ev store.Event
	if err := json.Unmarshal(got[0].body, &ev); err != nil || ev.Type != EventNodePaired || ev.ID != got[0].id || ev.Owner != store.HomeOwner {
		t.Fatalf("body %s", got[0].body)
	}
	if ev := outbox(t, e.st)[0]; ev.Attempts != 3 || ev.LastStatus != 204 {
		t.Fatalf("outbox row %+v", ev)
	}
	e.srv.events.nudge()
	time.Sleep(100 * time.Millisecond)
	if n := len(sink.deliveries()); n != 3 {
		t.Fatalf("a delivered event was sent again: %d", n)
	}
	// A derived id (quota.reached once per cap and window) is recorded once however often the cap trips.
	k, _, _ := e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: "q", DailyQuota: 1})
	for i := 0; i < 2; i++ {
		e.srv.quotaReached(store.HomeOwner, quotaData{Cap: "dailyQuota", Scope: "key", ID: k.ID, Limit: 1}, "2026-11-21")
		e.srv.events.seen = map[string]bool{} // not even the in-memory cache: the outbox id alone dedups
	}
	n := 0
	for _, ev := range outbox(t, e.st) {
		if ev.Type == EventQuotaReached {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("quota.reached recorded %d times", n)
	}
}

// A delivery that ends while the loop goes through the due events it has just read is not made a second time: the row in
// the loop's hands is older than the outcome.
func TestEventIsSentOnceInABurst(t *testing.T) {
	sink := &eventSink{}
	hook := httptest.NewServer(sink)
	defer hook.Close()
	e := newEnv(t, withWebhook(hook.URL))
	const n = 300
	for i := range n {
		e.srv.emit("", EventAccountEnabled, 2, accountData{Account: int64(i)})
	}
	waitFor(t, "all delivered", func() bool {
		for _, ev := range outbox(t, e.st) {
			if ev.State() != store.EventDelivered {
				return false
			}
		}
		return true
	})
	waitFor(t, "no delivery under way", func() bool {
		e.srv.events.mu.Lock()
		defer e.srv.events.mu.Unlock()
		return len(e.srv.events.inflight) == 0
	})
	if got := len(sink.deliveries()); got != n {
		t.Errorf("%d deliveries of %d events", got, n)
	}
	for _, ev := range outbox(t, e.st) {
		if ev.Attempts != 1 {
			t.Errorf("event %d: %d attempts", ev.Seq, ev.Attempts)
		}
	}
}

// When the outcome cannot be stored (a full disk), the event stays due. The receiver gets it again after the back-off, not
// as fast as the two sides can go.
func TestEventWebhookPausesWhenTheOutcomeIsNotStored(t *testing.T) {
	sink := &eventSink{}
	hook := httptest.NewServer(sink)
	defer hook.Close()
	e := newEnv(t, withWebhook(hook.URL))
	e.srv.events.setBackoff(time.Hour)
	if _, err := e.st.DB().Exec(`CREATE TRIGGER full BEFORE UPDATE ON events BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	e.srv.emit("", EventAccountEnabled, 2, accountData{Account: 1})
	waitFor(t, "the first delivery", func() bool { return len(sink.deliveries()) > 0 })
	for range 20 {
		e.srv.events.nudge()
		time.Sleep(5 * time.Millisecond)
	}
	if n := len(sink.deliveries()); n != 1 {
		t.Fatalf("%d deliveries of one event within a tenth of a second", n)
	}
}

// A quota.reached that could not be stored (a full disk) is recorded at the next refusal, once.
func TestQuotaReachedIsTriedAgainAfterAFailedWrite(t *testing.T) {
	e := newEnv(t, nil)
	exec := func(q string) {
		t.Helper()
		if _, err := e.st.DB().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	refuse := func() {
		e.srv.quotaReached(2, quotaData{Cap: "monthlyBytes", Scope: "account", ID: 2, Limit: 1}, "2026-11")
	}
	exec(`CREATE TRIGGER full BEFORE INSERT ON events BEGIN SELECT RAISE(ABORT, 'disk full'); END`)
	refuse()
	if evs := outbox(t, e.st); len(evs) != 0 {
		t.Fatalf("recorded on a full disk: %+v", evs)
	}
	exec(`DROP TRIGGER full`)
	for range 5 {
		refuse()
	}
	if evs := outbox(t, e.st); len(evs) != 1 || evs[0].Type != EventQuotaReached {
		t.Fatalf("%d events after the disk had room again, want 1", len(evs))
	}
}

// logCount counts the log lines that contain text.
type logCount struct {
	text string
	n    atomic.Int64
}

func (c *logCount) Write(b []byte) (int, error) {
	if strings.Contains(string(b), c.text) {
		c.n.Add(1)
	}
	return len(b), nil
}

// When the outbox cannot be read, the loop waits before it reads it again, although an event is due.
func TestEventLoopPausesWhenTheOutboxCannotBeRead(t *testing.T) {
	e := newEnv(t, withWebhook("http://127.0.0.1:1/"))
	// Damaged from the start: the loop runs already and would deliver a sound event.
	if _, err := e.st.DB().Exec(`INSERT INTO events(id,type,owner_id,created_at,body,attempts) VALUES('evt_damaged',?,2,?,'{}','damaged')`,
		EventAccountEnabled, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.st.NextEventDue(); !ok {
		t.Fatal("the damaged event is not due")
	}
	lines := &logCount{text: "reading the outbox failed"}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(lines, nil)))
	defer slog.SetDefault(old)
	e.srv.events.nudge()
	waitFor(t, "a failed read", func() bool { return lines.n.Load() > 0 })
	time.Sleep(300 * time.Millisecond)
	if n := lines.n.Load(); n > 2 { // one for the nudge, one if the loop had only just started
		t.Fatalf("the outbox was read %d times in 0.3 s", n)
	}
}

// While a receiver does not answer, the loop waits for the delivery's end instead of reading the outbox again and again;
// a retry that is scheduled for later still wakes it in time.
func TestEventLoopWaitsForARunningDelivery(t *testing.T) {
	hook := httptest.NewServer(&eventSink{block: true})
	defer hook.Close()
	defer hook.CloseClientConnections()
	e := newEnv(t, withWebhook(hook.URL))
	ev := e.srv.events
	if p := ev.pause(); p != ev.poll {
		t.Fatalf("empty outbox: pause %v, want %v", p, ev.poll)
	}
	e.srv.emit("", EventAccountEnabled, 2, accountData{Account: 1})
	waitFor(t, "the delivery starts", func() bool { ev.mu.Lock(); defer ev.mu.Unlock(); return len(ev.inflight) == 1 })
	if p := ev.pause(); p != ev.poll {
		t.Fatalf("delivery running: pause %v, want %v", p, ev.poll)
	}
	if err := e.st.EventRetry(outbox(t, e.st)[0].Seq, 503, time.Now().Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if p := ev.pause(); p <= 0 || p > 5*time.Second {
		t.Fatalf("retry in 5 s: pause %v", p)
	}
}

// A 4xx answer (other than 408/429) is final: the event is marked failed and stays in the pull feed.
func TestEventWebhookPermanentFailure(t *testing.T) {
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) }))
	defer hook.Close()
	e := newEnv(t, withWebhook(hook.URL))
	e.srv.emit("", EventAccountEnabled, 2, accountData{Account: 1})
	waitFor(t, "failed", func() bool { evs := outbox(t, e.st); return len(evs) == 1 && evs[0].State() == store.EventFailed })
	feed := e.do("GET", "/v1/admin/events", adminKey, nil).json(t)["events"].([]any)
	if d := feed[0].(map[string]any)["delivery"].(map[string]any); d["state"] != "failed" || d["lastStatus"] != float64(401) {
		t.Fatalf("feed %v", feed)
	}
}

// eventsHub is a hub on a database file, so a test can stop it and start another on the same data.
func eventsHub(t *testing.T, db, url string) (*Server, *store.Store, *httptest.Server) {
	t.Helper()
	cfg := config.Default()
	cfg.Name, cfg.AdminKey, cfg.KeyPepper, cfg.DataDir = "test-hub", adminKey, "test-pepper", t.TempDir()
	withWebhook(url)(&cfg)
	st, err := store.Open(db, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Seed(seed.Registry); err != nil {
		t.Fatal(err)
	}
	srv := New(cfg, st, Build{Version: "test"})
	return srv, st, httptest.NewServer(srv.Handler())
}

// A hub that stops while a delivery is in flight sends the event again after the restart, with the same id.
func TestEventOutboxReplaysAfterRestart(t *testing.T) {
	db := filepath.Join(t.TempDir(), "hub.db")
	stuck := &eventSink{block: true}
	hook1 := httptest.NewServer(stuck)
	srv, st, ts := eventsHub(t, db, hook1.URL)
	srv.emit("", EventAccountDisabled, 2, accountData{Account: 1})
	waitFor(t, "the delivery starts", func() bool { srv.events.mu.Lock(); defer srv.events.mu.Unlock(); return len(srv.events.inflight) == 1 })
	srv.Drain() // the hub stops mid-delivery
	ts.Close()
	st.Close()
	hook1.Close()
	st, err := store.Open(db, "")
	if err != nil {
		t.Fatal(err)
	}
	if evs := outbox(t, st); len(evs) != 1 || evs[0].State() != store.EventPending || evs[0].Attempts != 0 {
		t.Fatalf("outbox while the hub is down %+v", evs)
	}
	st.Close()
	ok := &eventSink{}
	hook2 := httptest.NewServer(ok)
	defer hook2.Close()
	srv, st, ts = eventsHub(t, db, hook2.URL)
	defer func() { srv.Drain(); ts.Close(); st.Close() }()
	waitFor(t, "replayed", func() bool { return len(ok.deliveries()) == 1 })
	evs := outbox(t, st)
	if got := ok.deliveries()[0]; got.id != evs[0].ID || ok.bad != 0 {
		t.Fatalf("replayed %s, want %s (bad %d)", got.id, evs[0].ID, ok.bad)
	}
	waitFor(t, "marked delivered", func() bool { return outbox(t, st)[0].State() == store.EventDelivered })
}

// Without the dev switch the SSRF guard keeps refusing a private address: nothing is sent, the event waits.
func TestEventWebhookSSRFGuard(t *testing.T) {
	sink := &eventSink{}
	hook := httptest.NewTLSServer(sink) // https://127.0.0.1:…
	defer hook.Close()
	e := newEnv(t, func(c *config.Config) {
		c.Events.Webhook = config.EventsWebhook{URL: hook.URL + "/x", Secret: testWebhookKey}
	})
	e.srv.events.setBackoff(time.Hour)
	e.srv.emit("", EventAccountEnabled, 2, accountData{Account: 1})
	waitFor(t, "an attempt", func() bool { evs := outbox(t, e.st); return len(evs) == 1 && evs[0].Attempts == 1 })
	if evs := outbox(t, e.st); evs[0].State() != store.EventPending || evs[0].LastStatus != 0 || len(sink.deliveries()) != 0 {
		t.Fatalf("private address reached: %+v, %d deliveries", evs[0], len(sink.deliveries()))
	}
	// The config refuses http without the switch, a URL without its secret, and credentials in the URL.
	dir := t.TempDir()
	sec := filepath.Join(dir, "s")
	writeFile(t, sec, "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw\n")
	short := filepath.Join(dir, "short")
	writeFile(t, short, "tooshort")
	for i, w := range []config.EventsWebhook{{URL: "http://hooks.example.com/x", SecretFile: sec}, {URL: "https://hooks.example.com/x"},
		{URL: "https://u:p@hooks.example.com/x", SecretFile: sec}, {URL: "https://hooks.example.com/x", SecretFile: short},
		{SecretFile: sec}, {URL: "https://hooks.example.com/x", SecretFile: filepath.Join(dir, "missing")}} {
		c := config.Default()
		c.Events.Webhook = w
		if err := c.Validate(func(string) string { return "" }); err == nil || !strings.Contains(err.Error(), "events.webhook") {
			t.Errorf("%d: %+v accepted (%v)", i, w, err)
		}
	}
	c := config.Default()
	c.Events.Webhook = config.EventsWebhook{URL: "https://hooks.example.com/x", SecretFile: sec}
	if err := c.Validate(func(string) string { return "" }); err != nil || len(c.Events.Webhook.Secret) != 24 {
		t.Fatalf("valid webhook refused: %v", err)
	}
}

// forbiddenEventKeys are fields no event may carry: content, contact data, addresses, names and secrets.
var forbiddenEventKeys = map[string]bool{"ip": true, "email": true, "mail": true, "name": true, "handle": true, "displayName": true,
	"prompt": true, "content": true, "body": true, "messages": true, "input": true, "output": true, "text": true, "secret": true,
	"token": true, "url": true, "userAgent": true, "device": true, "fingerprint": true, "detail": true, "note": true}

func scanKeys(t *testing.T, v any, path string) {
	switch x := v.(type) {
	case map[string]any:
		for k, sub := range x {
			if forbiddenEventKeys[k] {
				t.Errorf("event field %s.%s is forbidden", path, k)
			}
			scanKeys(t, sub, path+"."+k)
		}
	case []any:
		for _, sub := range x {
			scanKeys(t, sub, path+"[]")
		}
	}
}

// Every event type, produced by the real actions, carries ids, counts and timestamps only.
func TestEventPayloadsCarryNoContent(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	e.acctBrowser().register(newAuthenticator(), "alice", "") // account.created
	var owner int64
	_ = e.st.DB().QueryRow(`SELECT owner_id FROM users WHERE handle='alice'`).Scan(&owner)
	var acct int64
	_ = e.st.DB().QueryRow(`SELECT id FROM users WHERE handle='alice'`).Scan(&acct)
	e.ownerNode(owner, "alice.tv", []string{"stub-embed"}) // a key without an approval row is paired
	var nodeKey int64
	_ = e.st.DB().QueryRow(`SELECT id FROM keys WHERE name='alice.tv'`).Scan(&nodeKey)
	e.srv.nodePaired(nodeKey) // node.paired (ownerNode creates the key in the store directly)
	_, ak, _ := e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: "alice.app", Owner: owner, DailyQuota: 1})
	img := jpegBytes(t)
	for i := 0; i < 2; i++ { // the second request trips the daily quota: quota.reached
		e.do("POST", "/v1/models/stub-embed/run", ak, img, "Content-Type", "image/jpeg")
	}
	e.st.Flush()
	e.srv.events.usageDaily(time.Now().Add(24*time.Hour + time.Hour)) // today has closed: usage.daily
	path := fmt.Sprintf("/v1/admin/accounts/%d", owner)
	_ = acct
	for _, a := range []string{"/disable", "/enable"} {
		if r := e.do("POST", path+a, adminKey, nil); r.status != 200 {
			t.Fatalf("%s: %d %s", a, r.status, r.body)
		}
	}
	if r := e.do("DELETE", path, adminKey, []byte(`{"confirm":"alice"}`)); r.status != 200 { // account.deleted, node.removed
		t.Fatalf("delete: %d %s", r.status, r.body)
	}
	seen := map[string]bool{}
	for _, ev := range outbox(t, e.st) {
		var m map[string]any
		if err := json.Unmarshal(ev.Body, &m); err != nil {
			t.Fatal(err)
		}
		seen[ev.Type] = true
		scanKeys(t, m, ev.Type)
		for _, leak := range []string{"alice", "127.0.0.1", "sk-aigw", "stub-embed", "image/jpeg"} {
			if strings.Contains(string(ev.Body), leak) {
				t.Errorf("%s carries %q: %s", ev.Type, leak, ev.Body)
			}
		}
		if m["owner"] != float64(owner) {
			t.Errorf("%s: owner %v", ev.Type, m["owner"])
		}
	}
	for _, want := range []string{EventAccountCreated, EventNodePaired, EventQuotaReached, EventUsageDaily, EventAccountDisabled,
		EventAccountEnabled, EventAccountDeleted, EventNodeRemoved} {
		if !seen[want] {
			t.Errorf("no %s event (got %v)", want, seen)
		}
	}
	var ud map[string]any
	for _, ev := range outbox(t, e.st) {
		if ev.Type == EventUsageDaily {
			var m map[string]any
			_ = json.Unmarshal(ev.Body, &m)
			ud = m["data"].(map[string]any)
		}
	}
	// The refused request is counted too (as an error), as in GET /v1/admin/usage.
	if ud["requests"] != float64(2) || ud["errors"] != float64(1) || ud["relayed"] != float64(2) || ud["bytesIn"] != float64(len(img)) || ud["day"] != store.Day(time.Now()) {
		t.Fatalf("usage.daily %v", ud)
	}
}

// usage.daily is emitted once per owner after the day closes and its grace, also across restarts of the loop.
func TestUsageDailyOncePerDay(t *testing.T) {
	e := newEnv(t, nil)
	// A day in the future: the hub's own events loop runs on the real clock and must never reach it (it would
	// record the day as done before the test does).
	day := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, 30)
	before := store.Day(day.AddDate(0, 0, -1))
	e.st.Record(store.Entry{Time: day.Add(10 * time.Hour), Key: "a", Owner: 5, IP: "x", Method: "POST", Endpoint: "/v1/x", Model: "m", Status: 200})
	e.st.Record(store.Entry{Time: day.Add(11 * time.Hour), Key: "b", Owner: 6, IP: "x", Method: "POST", Endpoint: "/v1/x", Model: "m", Status: 500})
	e.st.Flush()
	_ = e.st.SetMeta(metaUsageThrough, before)
	count := func() int {
		n := 0
		for _, ev := range outbox(t, e.st) {
			if ev.Type == EventUsageDaily {
				n++
			}
		}
		return n
	}
	e.srv.events.usageDaily(day.Add(24*time.Hour + 5*time.Minute)) // within the grace: not yet
	if count() != 0 {
		t.Fatal("emitted before the grace ended")
	}
	e.srv.events.usageDaily(day.Add(24*time.Hour + 20*time.Minute))
	if count() != 2 {
		t.Fatalf("usage.daily %d", count())
	}
	_ = e.st.SetMeta(metaUsageThrough, before) // as if the hub crashed before saving its progress
	e.srv.events.usageDaily(day.Add(24*time.Hour + 30*time.Minute))
	if count() != 2 {
		t.Fatalf("emitted twice: %d", count())
	}
}

// The pull feed pages with a cursor, filters by owner and is for the admin key only.
func TestEventsPullFeed(t *testing.T) {
	e := newEnv(t, nil) // no webhook: events are recorded for the feed only
	for i := 0; i < 5; i++ {
		e.srv.emit("", EventNodePaired, int64(2+i%2), nodeData{Node: int64(i), Nodes: i})
	}
	type page struct {
		Events []struct {
			Seq      int64
			Event    store.Event
			Delivery struct{ State string }
		}
		Next string
		More bool
	}
	get := func(q string) page {
		r := e.do("GET", "/v1/admin/events"+q, adminKey, nil)
		var p page
		if err := json.Unmarshal(r.body, &p); err != nil || r.status != 200 {
			t.Fatalf("%s: %d %s", q, r.status, r.body)
		}
		return p
	}
	p := get("?limit=2")
	if len(p.Events) != 2 || !p.More || p.Events[0].Event.Type != EventNodePaired || p.Events[0].Delivery.State != "pending" {
		t.Fatalf("page 1 %+v", p)
	}
	ids := map[string]bool{}
	cursor, n := "", 0
	for {
		p := get("?limit=2&after=" + cursor)
		for _, ev := range p.Events {
			ids[ev.Event.ID] = true
			n++
		}
		if cursor == p.Next {
			break
		}
		cursor = p.Next
	}
	if n != 5 || len(ids) != 5 {
		t.Fatalf("walked %d events, %d ids", n, len(ids))
	}
	if p := get("?after=" + cursor); len(p.Events) != 0 || p.Next != cursor || p.More {
		t.Fatalf("past the end %+v", p)
	}
	if p := get("?owner=3"); len(p.Events) != 2 {
		t.Fatalf("owner 3: %+v", p)
	}
	for _, bad := range []string{"?after=x", "?after=-1", "?limit=0", "?limit=1001", "?owner=y"} {
		if r := e.do("GET", "/v1/admin/events"+bad, adminKey, nil); r.status != 400 {
			t.Errorf("%s: %d", bad, r.status)
		}
	}
	client := e.key("c", store.KindClient, nil, 0)
	if r := e.do("GET", "/v1/admin/events", client, nil); r.status != 403 && r.status != 401 {
		t.Fatalf("a client key read the feed: %d", r.status)
	}
	if r := e.do("GET", "/v1/admin/events", "", nil); r.status != 401 {
		t.Fatalf("no key: %d", r.status)
	}
	if r := e.do("POST", "/v1/admin/events", adminKey, nil); r.status != 405 {
		t.Fatalf("POST: %d", r.status)
	}
}

func writeFile(t *testing.T, path, s string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}
