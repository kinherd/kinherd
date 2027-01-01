// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"crypto/ecdh"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/sealing"
)

// What one request reads from the database. Counts, not times, so the tests say the same on a busy machine.

// MayEarn asks the fake's CanEarn for each node (the embedded store knows nothing of the test's freezes and caps).
func (l *marketLedger) MayEarn(buyer int64, at []store.SellerNode, amounts []credits.Micro, pol credits.EarnPolicy, now time.Time) ([]bool, error) {
	out := make([]bool, len(at))
	for i, n := range at {
		out[i], _, _ = l.CanEarn(n.Seller, buyer, n.NodeKey, amounts[i], pol, now)
	}
	return out, nil
}

// queryLog is the SQL driver "sqlite-log": SQLite, with every query written down. Writes come from the audit writer in
// the background, so they are left out.
type queryLog struct {
	mu sync.Mutex
	qs []string
}

var queries = &queryLog{}

func init() {
	db, err := sql.Open("sqlite", "")
	if err != nil {
		panic(err)
	}
	sql.Register("sqlite-log", logDriver{db.Driver()})
	db.Close()
}

// take returns the queries since the last call.
func (l *queryLog) take() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := l.qs
	l.qs = nil
	return out
}

type logDriver struct{ driver.Driver }

func (d logDriver) Open(name string) (driver.Conn, error) {
	c, err := d.Driver.Open(name)
	return logConn{c}, err
}

type logConn struct{ driver.Conn }

func (c logConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	queries.mu.Lock()
	queries.qs = append(queries.qs, strings.Join(strings.Fields(q), " "))
	queries.mu.Unlock()
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, q, args)
}

func (c logConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, q, args)
}

func (c logConn) PrepareContext(ctx context.Context, q string) (driver.Stmt, error) {
	return c.Conn.(driver.ConnPrepareContext).PrepareContext(ctx, q)
}

func (c logConn) BeginTx(ctx context.Context, o driver.TxOptions) (driver.Tx, error) {
	return c.Conn.(driver.ConnBeginTx).BeginTx(ctx, o)
}

// readsHub is a hub in credits mode on a logged database: bob has a device of his own, and every account added with
// foreign shares one for credits. Addresses come from X-Forwarded-For, so the same-network rule is the real one.
type readsHub struct {
	*env
	job     *ecdh.PrivateKey // of bob.mac
	first   *ecdh.PrivateKey // of acc0.pc
	foreign int
	app     string // bob's key with reach "market", which may use shared devices
	own     string // bob's key for his own devices
}

const readsClient = "198.51.100.4"

func newReadsHub(t *testing.T) *readsHub {
	t.Helper()
	cfg := config.Default()
	cfg.Name, cfg.AdminKey, cfg.KeyPepper, cfg.DataDir = "test-hub", adminKey, "test-pepper", t.TempDir()
	cfg.TrustedPrefixes = []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}
	cfg.Accounts.Enabled, cfg.Groups.Enabled = true, true
	cfg.Market.Enabled, cfg.Market.PriceTable = true, true
	cfg.Market.MinPrice, cfg.Market.MaxPrice = 1, 100
	cfg.Market.MaxEarnPerDay, cfg.Market.PairSharePercent = 100000, 50
	cfg.Sealing.RatePerSec, cfg.Sealing.NodeRatePerSec = 100000, 100000
	cfg.DefaultRatePerMinute = 100000
	src, err := templateDB()
	if err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(t.TempDir(), "hub.db")
	if err := copyFile(src, db); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(db, "", store.WithDriver("sqlite-log"))
	if err != nil {
		t.Fatal(err)
	}
	srv := New(cfg, st, Build{Version: "test"})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() { srv.Drain(); srv.nodes.WaitSessions(5 * time.Second); ts.Close(); st.Close() })
	h := &readsHub{env: &env{t: t, srv: srv, st: st, ts: ts, cfg: cfg}}
	h.pushTable(`{"version":"t1","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"models":{"stub-embed":1}}`)
	bob := h.owner("bob")
	h.grant(bob, "1000")
	h.job = h.device(bob, "bob.mac", "203.0.113.9")
	for name, k := range map[string]*string{store.ReachMarket: &h.app, store.ReachOwn: &h.own} {
		_, *k, err = st.CreateKey(cfg.KeyPepper, store.NewKey{Name: "bob-" + name, Kind: store.KindClient, Owner: bob, Scopes: []string{"*"}, Reach: name, Shared: name == store.ReachMarket})
		if err != nil {
			t.Fatal(err)
		}
	}
	return h
}

func (h *readsHub) device(owner int64, name, ip string) *ecdh.PrivateKey {
	job, _ := h.sealedNode(owner, name, fakenode.Options{Models: []protocol.Model{fakenode.DefaultModels()[0], fakenode.ChatModel("llm")},
		Features: streaming, Header: http.Header{"X-Forwarded-For": {ip}}})
	return job
}

// grow adds accounts with a shared device until there are n.
func (h *readsHub) grow(n int) {
	for ; h.foreign < n; h.foreign++ {
		name := fmt.Sprintf("acc%d.pc", h.foreign)
		job := h.device(h.owner(fmt.Sprint("acc", h.foreign)), name, fmt.Sprintf("192.0.%d.9", h.foreign))
		if h.foreign == 0 {
			h.first = job
		}
		h.share(name, "stub-embed")
	}
}

// cost is what one call of f takes once the caches are warm: the queries and the allocated bytes of the cheapest of
// several calls, since the hub's background loops read and allocate too.
func cost(f func()) (qs []string, bytes uint64) {
	f()
	for i := range 8 {
		var a, b runtime.MemStats
		queries.take()
		runtime.ReadMemStats(&a)
		f()
		runtime.ReadMemStats(&b)
		if q := queries.take(); i == 0 || len(q) < len(qs) {
			qs = q
		}
		if n := b.TotalAlloc - a.TotalAlloc; i == 0 || n < bytes {
			bytes = n
		}
	}
	return qs, bytes
}

// A request reads the same few rows however many other accounts offer the model, and however much they earned today.
func TestReadsPerRequest(t *testing.T) {
	h := newReadsHub(t)
	ok := func(r resp) {
		t.Helper()
		if r.status != 200 {
			t.Fatalf("%d %s", r.status, r.body)
		}
	}
	from := []string{"X-Forwarded-For", readsClient}
	get := func(path string) func() { return func() { ok(h.do("GET", path, h.app, nil, from...)) } }
	chat := []byte(`{"model":"llm","messages":[{"role":"user","content":"hi"}]}`)
	requests := []struct {
		name   string
		market bool
		want   int // queries of the request
		loops  int // and up to this many more by the event and alert loops, which answer a settlement in their own time
		f      func()
	}{
		{"sealed run on the own device", true, 3, 0, func() {
			r, _ := h.sealedRunOnly(h.app, "stub-embed", "bob.mac", h.job, 1000, from...)
			ok(r)
		}},
		{"sealed run on a priced device", true, 31, 6, func() {
			r, m := h.sealedRunOnly(h.app, "stub-embed", "acc0.pc", h.first, 1000, from...)
			if ok(r); m["charged"] != 1.0 {
				t.Fatalf("not charged: %s", r.body)
			}
		}},
		{"GET /v1/sealing/keys", true, 7, 0, get("/v1/sealing/keys?model=stub-embed")},
		{"GET /v1/models", true, 3, 0, get("/v1/models")},
		{"GET /v1/nodes", true, 2, 0, get("/v1/nodes")},
		{"chat, market off", false, 0, 0, func() { ok(h.do("POST", "/openai/v1/chat/completions", h.own, chat, from...)) }},
		{"sealed run, market off", false, 0, 0, func() {
			r, _ := h.sealedRunOnly(h.own, "stub-embed", "bob.mac", h.job, 1000, from...)
			ok(r)
		}},
	}
	one := map[string]uint64{} // the bytes with one device
	check := func(what string) {
		t.Helper()
		get("/v1/sealing/keys?model=stub-embed")() // a run needs the prices this names; not counted with it
		for _, r := range requests {
			h.srv.cfg.Market.Enabled = r.market
			qs, bytes := cost(r.f)
			h.srv.cfg.Market.Enabled = true
			t.Logf("%-16s %-30s %3d queries %5d KB", what, r.name, len(qs), bytes>>10)
			if _, second := one[r.name]; !second {
				one[r.name] = bytes
			}
			if len(qs) < r.want || len(qs) > r.want+r.loops {
				t.Errorf("%s, %s: %d queries, want %d to %d:\n%s", what, r.name, len(qs), r.want, r.want+r.loops, strings.Join(qs, "\n"))
			}
			if bytes > 20*one[r.name] { // an answer that lists 50 devices is longer, but nothing is copied per device
				t.Errorf("%s, %s: %d KB, with one device %d KB", what, r.name, bytes>>10, one[r.name]>>10)
			}
			if i := slices.IndexFunc(qs, func(q string) bool { return strings.Contains(q, "holds WHERE key_id=?") }); i >= 0 {
				t.Errorf("%s: adds up the spend of a key without a budget: %s", r.name, qs[i])
			}
		}
	}
	for _, n := range []int{1, 8, 50} {
		h.grow(n)
		check(fmt.Sprint(n, " devices"))
	}
	tx, err := h.st.DB().Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := range 10_000 {
		if _, err := tx.Exec(`INSERT INTO credit_earn_daily(day,seller,buyer,earned,requests) VALUES(?,?,?,1,1)`, store.Day(time.Now()), 1000+i%1000, 5000+i/1000); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	check("10,000 earnings")
}

// A name a client made up is not kept: 60 of them, 1 MB each, leave nothing in memory.
func TestMadeUpModelNamesAreNotKept(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.DefaultRatePerMinute = 1000 })
	e.node("mac", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("llm")}})
	key := e.key("app", "client", nil, 0)
	ask := func(i int) {
		name := fmt.Sprint(i) + strings.Repeat("x", 1<<20)
		if r := e.do("POST", "/openai/v1/chat/completions", key, []byte(`{"model":"`+name+`","messages":[{"role":"user","content":"hi"}]}`)); r.status != 404 {
			t.Fatalf("%d %s", r.status, r.body)
		}
	}
	heap := func() int64 {
		e.st.Flush()
		http.DefaultClient.CloseIdleConnections()
		runtime.GC()
		runtime.GC() // empties what the pools still hold
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return int64(m.HeapAlloc)
	}
	ask(0)
	before := heap()
	for i := range 60 {
		ask(i + 1)
	}
	if kept := heap() - before; kept > 1<<20 {
		t.Errorf("60 requests left %d KB in memory", kept>>10)
	}
}

// A sealed request whose node is no longer offered when it is routed is told to fetch the keys again: no other node can
// open it. A local-only key hears that its node is not on the LAN, also when another one is.
func TestSealedRunWhoseNodeIsNotOffered(t *testing.T) {
	h := newReadsHub(t)
	bob, err := h.st.NodeOwner("bob.mac")
	if err != nil {
		t.Fatal(err)
	}
	h.sealedNode(bob, "bob.lan", fakenode.Options{})
	route := func(local bool) *apierr.Failure {
		ri := &reqInfo{principal: &auth.Principal{Name: "app", Kind: store.KindClient, Owner: bob, Local: local}, lan: true, sealedTo: "bob.mac"}
		_, f := h.srv.route(context.Background(), ri, "stub-embed", sealing.ContentType, []byte("sealed"))
		return f
	}
	for _, market := range []bool{true, false} {
		h.srv.cfg.Market.Enabled = market
		if f := route(true); f == nil || f.Code != apierr.NotLocal {
			t.Errorf("market %v, local only: %+v", market, f)
		}
		for _, on := range []bool{false, true} {
			if _, err := h.st.UpsertListing(store.Listing{Owner: bob, Node: "bob.mac", Model: "stub-embed", Enabled: on, Visibility: store.VisibilityPrivate}); err != nil {
				t.Fatal(err)
			}
			if f := route(false); !on && (f == nil || f.Code != apierr.JobKeyUnknown) || on && f != nil && f.Code == apierr.JobKeyUnknown {
				t.Errorf("market %v, offered %v: %+v", market, on, f)
			}
		}
	}
}
