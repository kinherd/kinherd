// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"crypto/ecdh"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/sealing"
)

// tryEnv is a hub with accounts and credits; alice has a balance and a device "phone" with a picture and a chat model.
func tryEnv(t *testing.T) (e *env, b *acctBrowser, owner int64, job *ecdh.PrivateKey) {
	t.Helper()
	e = accountEnv(t, func(c *config.Config) {
		c.Accounts.Registration = store.RegistrationOpen
		c.Market.Enabled, c.Market.PriceTable = true, true
		c.Market.MinPrice, c.Market.MaxPrice, c.Market.FeePercent = 1, 100, 15
	})
	installMarketLedger(e)
	e.pushTable(`{"version":"t1","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"models":{"stub-embed":1,"rare":1}}`)
	b, owner = creditsUser(e, "alice")
	e.grant(owner, "50")
	job, _ = e.sealedNode(owner, "alice.phone", fakenode.Options{Models: append(fakenode.DefaultModels(), fakenode.ChatModel("talk"))})
	return e, b, owner, job
}

// tryRun seals body to node and sends it as the page does; hdr replaces or adds headers.
func (b *acctBrowser) tryRun(csrf, model, node string, job *ecdh.PrivateKey, ctype string, body []byte, hdr ...string) (int, map[string]any, []byte) {
	b.t.Helper()
	return b.tryRunOn(csrf, model, "", node, job, ctype, body, hdr...)
}

// tryRunOn is tryRun with more in its query.
func (b *acctBrowser) tryRunOn(csrf, model, more, node string, job *ecdh.PrivateKey, ctype string, body []byte, hdr ...string) (int, map[string]any, []byte) {
	b.t.Helper()
	env, pending, err := sealing.SealRequest(job.PublicKey().Bytes(), sealing.Binding{Node: node, Model: model}, ctype, body, time.Now())
	if err != nil {
		b.t.Fatal(err)
	}
	h := map[string]string{"X-CSRF-Token": csrf}
	for i := 0; i+1 < len(hdr); i += 2 {
		h[hdr[i]] = hdr[i+1]
	}
	res, raw := b.do(http.MethodPost, "/account/api/try/run?model="+model+more, sealing.ContentType, bytes.NewReader(env), h)
	m := map[string]any{}
	_ = json.Unmarshal([]byte(raw), &m)
	s, _ := m["sealed"].(string)
	if s == "" {
		return res.StatusCode, m, nil
	}
	renv, _ := decodeB64(s)
	_, opened, err := pending.OpenResponse(renv)
	if err != nil {
		b.t.Fatal(err)
	}
	return res.StatusCode, m, opened
}

func TestTryOwnDevice(t *testing.T) {
	e, b, owner, job := tryEnv(t)
	csrf, before := b.csrf("/account/try"), e.balance(owner)
	res, body := b.get("/account/api/try/keys?model=stub-embed&bytes=100")
	var list struct{ Keys []keyBundle }
	_ = json.Unmarshal([]byte(body), &list)
	if res.StatusCode != 200 || len(list.Keys) != 1 || list.Keys[0].Node != "alice.phone" || list.Keys[0].Price["own"] != true {
		t.Fatalf("keys: %d %s", res.StatusCode, body)
	}
	picture := bytes.Repeat([]byte("x"), 200<<10) // larger than any form of the account pages may be
	chat := []byte(`{"messages":[{"role":"user","content":"hello there"}]}`)
	for _, tc := range []struct {
		model, ctype, want string
		body               []byte
	}{{"stub-embed", "image/jpeg", `"embedding"`, picture}, {"talk", "application/json", "hello there", chat}} {
		st, m, opened := b.tryRun(csrf, tc.model, "alice.phone", job, tc.ctype, tc.body)
		if st != 200 || m["charged"] != 0.0 || !strings.Contains(string(opened), tc.want) {
			t.Errorf("%s: %d %v %s", tc.model, st, m, opened)
		}
	}
	if after := e.balance(owner); after != before {
		t.Errorf("balance %s, was %s", after, before)
	}
	e.st.Flush()
	rows, _, _ := e.st.AuditPage(10, 0, store.BrowserKeyName("alice"), "")
	if len(rows) != 3 || rows[0].Model != "talk" || rows[0].Node != "alice.phone" || rows[0].Owner != owner {
		t.Errorf("log: %+v", rows)
	}
}

func TestTryRefusals(t *testing.T) {
	e, b, _, job := tryEnv(t)
	csrf, img := b.csrf("/account/try"), []byte("picture")
	run := func(b *acctBrowser, csrf string, hdr ...string) int {
		st, m, _ := b.tryRun(csrf, "stub-embed", "alice.phone", job, "image/jpeg", img, hdr...)
		if m["sealed"] != nil {
			t.Errorf("an answer: %v", m)
		}
		return st
	}
	out := e.acctBrowser()
	if st := run(out, out.csrf("/account/signin")); st != http.StatusUnauthorized {
		t.Errorf("signed out: %d", st)
	}
	if res, _ := out.get("/account/api/try/keys?model=stub-embed"); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("keys signed out: %d", res.StatusCode)
	}
	if st := run(b, strings.Repeat("0", 64)); st != http.StatusForbidden {
		t.Errorf("wrong token: %d", st)
	}
	for _, origin := range []string{"https://other.test", "null", ""} {
		if st := run(b, csrf, "Origin", origin); st != http.StatusForbidden {
			t.Errorf("origin %q: %d", origin, st)
		}
	}
	if res, _ := b.get("/account/api/try/run?model=stub-embed"); res.StatusCode != http.StatusNotFound {
		t.Errorf("GET run: %d", res.StatusCode)
	}
	if res, _ := b.do(http.MethodPost, "/account/api/try/run?model=stub-embed", "image/jpeg", bytes.NewReader(jpegBytes(t)), map[string]string{"X-CSRF-Token": csrf}); res.StatusCode != http.StatusUnsupportedMediaType {
		t.Errorf("unsealed: %d", res.StatusCode)
	}
	for _, n := range e.srv.Nodes().Snapshot() {
		if n.Served != 0 {
			t.Errorf("%s ran %d requests", n.Name, n.Served)
		}
	}
}

// Without others=1 other accounts' devices do not exist here, whatever the balance and whatever the row under the page says.
func TestTryOnlyOwnDevices(t *testing.T) {
	e, b, owner, _ := tryEnv(t)
	_, bob := creditsUser(e, "bob")
	model := func(id string) []protocol.Model {
		return []protocol.Model{{ID: id, Version: "1", Task: "image-embedding", Backend: "stub-cpu", State: "loaded"}}
	}
	market, _ := e.sealedNode(bob, "bob.tv", fakenode.Options{Models: model("rare")})
	private, _ := e.sealedNode(bob, "bob.pc", fakenode.Options{Models: model("secret")})
	e.share("bob.tv", "rare")
	family, familyID := e.sealedNode(bob, "bob.pi", fakenode.Options{Models: model("family")}) // for alice too, in a trusted group
	g, err := e.st.CreateGroup(bob, "Family")
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(e.st.InviteToGroup(bob, g.ID, "alice"), e.st.AnswerGroupInvite(owner, g.ID, true), e.st.ShareNode(bob, g.ID, familyID, []string{"*"})); err != nil {
		t.Fatal(err)
	}
	other, _, err := e.st.CreateOwnerKey(e.cfg.KeyPepper, store.NewKey{Name: "alice.app", Owner: owner, Reach: store.ReachMarket, Shared: true}, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"rare", "family"} {
		if !e.srv.visibleTo(e.srv.auth.PrincipalOf(other.ID), id) {
			t.Fatalf("a key with every switch on does not reach %s: the test shows nothing", id)
		}
	}
	row, err := e.st.BrowserKey(owner, "alice")
	if err != nil {
		t.Fatal(err)
	}
	// before each request an operator gives the row to bob, with the market switch on; the other switch is on all the time
	if _, err := e.st.DB().Exec(`UPDATE keys SET shared=1 WHERE id=?`, row.ID); err != nil {
		t.Fatal(err)
	}
	give := func() {
		t.Helper()
		if r := e.do("PATCH", fmt.Sprintf("/v1/admin/keys/%d", row.ID), adminKey, fmt.Appendf(nil, `{"owner":%d,"reach":"market"}`, bob)); r.status != 200 {
			t.Fatalf("the row to bob: %d %s", r.status, r.body)
		}
	}
	csrf, before := b.csrf("/account/try"), e.balance(owner)
	for _, tc := range []struct {
		model, node string
		job         *ecdh.PrivateKey
	}{{"rare", "bob.tv", market}, {"secret", "bob.pc", private}, {"family", "bob.pi", family}, {"none", "bob.pc", private}} {
		give()
		if res, body := b.get("/account/api/try/keys?model=" + tc.model); res.StatusCode != http.StatusNotFound || !strings.Contains(body, "model_not_found") {
			t.Errorf("keys %s: %d %s", tc.model, res.StatusCode, body)
		}
		give()
		if st, m, _ := b.tryRun(csrf, tc.model, tc.node, tc.job, "image/jpeg", []byte("x")); st != http.StatusNotFound || errOf(m) != "model_not_found" {
			t.Errorf("run %s: %d %v", tc.model, st, m)
		}
	}
	if _, page := b.get("/account/try"); strings.Count(page, "rare") != 2 || !strings.Contains(page, ` disabled>somebody else's device: rare</option>`) || strings.Contains(page, "secret") || !strings.Contains(page, ` disabled>somebody else's device: family</option>`) || strings.Contains(page, "bob") {
		t.Errorf("the page names another account's device, or a model of it that the switch does not offer: %s", page)
	}
	if after := e.balance(owner); after != before {
		t.Errorf("balance %s, was %s", after, before)
	}
}

func TestTryEndsWithTheAccount(t *testing.T) {
	for _, end := range []string{"disable", "delete"} {
		e, b, owner, job := tryEnv(t)
		csrf := b.csrf("/account/try")
		if st, m, _ := b.tryRun(csrf, "stub-embed", "alice.phone", job, "image/jpeg", []byte("x")); st != 200 {
			t.Fatalf("before: %d %v", st, m)
		}
		method, path := "POST", ownerPath(store.User{Owner: owner}, "/disable")
		if end == "delete" {
			method, path = "DELETE", ownerPath(store.User{Owner: owner}, "")
		}
		r := e.do(method, path, adminKey, []byte(`{"confirm":"alice"}`))
		if r.status != 200 {
			t.Fatalf("%s: %d %s", end, r.status, r.body)
		}
		if st, m, _ := b.tryRun(csrf, "stub-embed", "alice.phone", job, "image/jpeg", []byte("x")); st != http.StatusForbidden && st != http.StatusUnauthorized {
			t.Errorf("run after %s: %d %v", end, st, m)
		}
		if res, _ := b.get("/account/api/try/keys?model=stub-embed"); res.StatusCode != http.StatusUnauthorized {
			t.Errorf("keys after %s: %d", end, res.StatusCode)
		}
		if ks, err := e.st.OwnerKeys(owner, false); end == "delete" && (err != nil || len(ks) != 0) {
			t.Errorf("active keys after delete: %v %v", ks, err)
		}
	}
}

func TestTryLimits(t *testing.T) {
	e, b, owner, job := tryEnv(t)
	csrf := b.csrf("/account/try")
	run := func() (int, map[string]any) {
		st, m, _ := b.tryRun(csrf, "stub-embed", "alice.phone", job, "image/jpeg", []byte("x"))
		return st, m
	}
	l, _ := e.st.AccountLimits(owner)
	set := func(change func(*store.Limits)) {
		n := l
		change(&n)
		if err := e.st.SetAccountLimits(owner, n); err != nil {
			t.Fatal(err)
		}
	}
	set(func(n *store.Limits) { n.RatePerMin = 2 })
	for i := range 3 {
		if st, m := run(); (st == 200) != (i < 2) || i == 2 && errOf(m) != "rate_limited" {
			t.Errorf("request %d of 2 a minute: %d %v", i+1, st, m)
		}
	}
	// the day's requests of this page count after a restart too, without the refused one: the count comes from the usage table
	e.st.Flush()
	if n, err := e.st.OwnerRequestsOnDay(owner, store.Day(time.Now())); err != nil || n != 2 {
		t.Errorf("requests of the account today: %d %v", n, err)
	}
	set(func(n *store.Limits) { n.RatePerMin, n.DailyQuota = 0, 1 })
	row, err := e.st.BrowserKey(owner, "alice")
	if err != nil {
		t.Fatal(err)
	}
	home := store.HomeOwner // has no limits: a row that an operator gave away is still under its account's
	for _, u := range []store.KeyMarket{{}, {Owner: &home}} {
		if _, err := e.st.UpdateKeyMarket(row.ID, u); err != nil {
			t.Fatal(err)
		}
		if st, m := run(); st != http.StatusTooManyRequests || errOf(m) != "quota_exceeded" {
			t.Errorf("over the day's quota: %d %v", st, m)
		}
	}
	if n, err := e.st.OwnerRequestsOnDay(owner, store.Day(time.Now())); err != nil || n != 2 {
		t.Errorf("requests of the account today, after its row was given away: %d %v", n, err)
	}
	// one request of the account at a time: refused while another runs, and each one that ends gives its place back
	set(func(n *store.Limits) { n.RatePerMin, n.DailyQuota, n.MaxInFlight = 0, 0, 1 })
	ended, d := e.srv.auth.Enter(e.srv.auth.PrincipalOfKey(row))
	if d != nil {
		t.Fatal(d)
	}
	if st, m := run(); st != http.StatusTooManyRequests && st != http.StatusServiceUnavailable || errOf(m) != "busy" {
		t.Errorf("while another request runs: %d %v", st, m)
	}
	if res, body := b.get("/account/api/try/keys?model=stub-embed"); !strings.Contains(body, `"busy"`) {
		t.Errorf("keys while another request runs: %d %s", res.StatusCode, body)
	}
	ended()
	for range 2 {
		if st, m := run(); st != 200 {
			t.Errorf("after it ended: %d %v", st, m)
		}
		if res, body := b.get("/account/api/try/keys?model=stub-embed"); res.StatusCode != 200 {
			t.Errorf("keys after it ended: %d %s", res.StatusCode, body)
		}
	}
	set(func(n *store.Limits) { n.RatePerMin, n.DailyQuota, n.MaxInFlight = 0, 0, 0 })
	big := bytes.Repeat([]byte("x"), e.cfg.MaxBodyMB<<20)
	if st, m, _ := b.tryRun(csrf, "stub-embed", "alice.phone", job, "image/jpeg", big); st != http.StatusRequestEntityTooLarge || errOf(m) != "payload_too_large" {
		t.Errorf("over the size limit: %d %v", st, m)
	}
}

// The row under the page is no key: not counted, in no list, good for no secret, and there once however many tabs start it.
func TestTryRowIsNoKey(t *testing.T) {
	e, b, owner, job := tryEnv(t)
	l, _ := e.st.AccountLimits(owner)
	l.MaxKeys = 1
	if err := e.st.SetAccountLimits(owner, l); err != nil {
		t.Fatal(err)
	}
	csrf := b.csrf("/account/try")
	tabs := []*acctBrowser{b, {t: t, base: b.base, origin: b.origin, cookies: map[string]string{}}}
	for k, v := range b.cookies {
		tabs[1].cookies[k] = v
	}
	var wg sync.WaitGroup
	for _, tab := range tabs {
		wg.Go(func() {
			for range 3 {
				if st, m, _ := tab.tryRun(csrf, "stub-embed", "alice.phone", job, "image/jpeg", []byte("x")); st != 200 {
					t.Errorf("one of two tabs: %d %v", st, m)
				}
			}
		})
	}
	wg.Wait()
	e.st.Flush()

	row, err := e.st.BrowserKey(owner, "alice")
	if err != nil {
		t.Fatal(err)
	}
	all, _ := e.st.OwnerKeys(owner, true)
	rows := 0
	for _, k := range all {
		if k.Name == store.BrowserKeyName("alice") {
			rows++
			if k.ID != row.ID || k.Enabled || k.RevokedAt == nil || k.Prefix != "" {
				t.Errorf("the row: %+v", k)
			}
		}
	}
	if rows != 1 {
		t.Errorf("%d rows", rows)
	}
	var hash string
	if err := e.st.DB().QueryRow(`SELECT hash FROM keys WHERE id=?`, row.ID).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{hash, store.BrowserKeyName("alice"), store.SecretPrefix} {
		if r := e.do("GET", "/v1/models", secret, nil); r.status != http.StatusUnauthorized {
			t.Errorf("signed in with %q: %d", secret, r.status)
		}
	}
	// the one key that the account may have can still be made, but not with the row's name
	if _, body := b.form("/account/keys", b.csrf("/account"), url.Values{"name": {"browser page"}}); !strings.Contains(body, "Name: letters, digits") {
		t.Error("a key with the row's name")
	}
	if _, body := b.form("/account/keys", b.csrf("/account"), url.Values{"name": {"mine"}}); !strings.Contains(body, "New key: mine") {
		t.Errorf("the account's own key: %s", body)
	}
	u, err := e.st.UserByOwner(owner)
	if err != nil {
		t.Fatal(err)
	}
	data := map[string]any{}
	if err := e.srv.acct.overview(data, u); err != nil {
		t.Fatal(err)
	}
	use, _ := data["BrowserPage"].(*acctKey)
	if use == nil || use.Requests != 6 || data["Requests7d"] != int64(6) || data["KeyCount"] != 1 || len(data["Keys"].([]*acctKey)) != 1 {
		t.Errorf("overview: %+v, %v", use, data)
	}
	if _, body := b.get("/account"); !strings.Contains(text(body), "The page Try it , without a key: 6 requests in 7 days") || !strings.Contains(text(body), "Each question or picture counts as two: one to find the device, one for the answer.") {
		t.Errorf("the overview does not name the page's use: %s", text(body))
	}
	if data["StepRequest"] != false {
		t.Error("the guide says that the key was used")
	}
}

// The page has one form for each kind of model, and says of every other device of the account what it waits for.
func TestTryPage(t *testing.T) {
	e, b, owner, _ := tryEnv(t)
	waits := func(reason string) fakenode.Options {
		return fakenode.Options{Protections: &protocol.Protections{RequireIdle: true, IdleMinutes: 5, Reason: reason}}
	}
	for name, reason := range map[string]string{"tablet": "on battery; screen on", "pc": "CPU busy (40 % by other processes); serving after 5m0s idle", "mini": "user active; serving after 5m0s idle",
		"box": "hot (80 °C)", "pad": "screen off for less than 5 min", "car": "on mobile or metered data", "lamp": "a <new> reason"} {
		e.sealedNode(owner, "alice."+name, waits(reason))
	}
	_, bob := creditsUser(e, "bob")
	e.sealedNode(bob, "bob.cam", waits("screen on"))
	e.sealedNode(owner, "alice.mac", fakenode.Options{Models: []protocol.Model{{ID: "names", Version: "1", Task: "image-classification", State: "loaded"},
		{ID: "odd", Version: "1", Task: "speech", State: "loaded"}, {ID: "talk", Version: "1", Task: "chat", State: "loaded"}, {ID: "talk-2", Version: "1", Task: "chat", State: "loaded"}}})
	e.sealedNode(owner, "alice.new", fakenode.Options{Models: []protocol.Model{}})
	// too old: one without a job key, and two that refuse sealed chats, the second with a model for pictures beside it
	e.ownerNode(owner, "alice.oldphone", []string{"stub-embed"})
	linux := protocol.Device{Manufacturer: "Example", Model: "PC", OS: "Linux 6.1"}
	e.sealedNode(owner, "alice.oldpc", fakenode.Options{Device: linux, NoSealedChat: true, Models: []protocol.Model{fakenode.ChatModel("big"), fakenode.ChatModel("talk")}})
	e.sealedNode(owner, "alice.oldbox", fakenode.Options{Device: linux, NoSealedChat: true, Models: []protocol.Model{fakenode.ChatModel("big"), {ID: "rare", Version: "1", Task: "image-embedding", State: "loaded"}}})
	if _, _, err := e.st.CreateOwnerKey(e.cfg.KeyPepper, store.NewKey{Name: "alice.attic", Kind: store.KindNode, Owner: owner}, 20); err != nil {
		t.Fatal(err)
	}
	_, page := b.get("/account/try")
	page = strings.Join(strings.Fields(page), " ")
	for _, want := range []string{
		`<a href="/account/try" aria-current="page">Try it</a>`,
		`<option value="rare">oldbox: rare</option> <option value="stub-embed">phone: stub-embed</option>`,
		`<form data-kind="labels" autocomplete="off"><fieldset disabled> <p class="where"><strong>mac</strong> answers, with the model <code>names</code>.</p>`,
		`<option value="talk">mac or phone: talk</option> <option value="talk-2">mac: talk-2</option>`,
		`This page has no form for <code>odd</code> on mac, but a program can use it.`,
		`<li data-states="battery screen">`, `Waiting until it is plugged in and its screen is off for 5 minutes.</span> <span><code>stub-embed</code> </span>`,
		`<div class="name">pad <span class="badge">screen on, or just switched off</span></div> <div class="meta"><span>Waiting until its screen is off for 5 minutes.`,
		`<div class="name">oldphone <span class="badge">needs an update</span></div> <div class="meta"><span>Its Kinherd app or program is too old to use <code>stub-embed</code> here. Update it, then look again.</span>`,
		`<div class="name">oldpc <span class="badge">needs an update</span></div> <div class="meta"><span>Its Kinherd app or program is too old to use <code>big</code>, <code>talk</code> here.`,
		`<div class="name">oldbox <span class="badge">needs an update</span></div> <div class="meta"><span>Its Kinherd app or program is too old to use <code>big</code> here.`,
		`<li data-states="in-use"> <div class="name">mini <span class="badge">in use, or just used</span></div> <div class="meta"><span>Waiting until nobody uses this computer for 5 minutes.`,
		`<li data-states="busy"> <div class="name">pc <span class="badge">busy with other programs</span></div> <div class="meta"><span>Waiting until other programs leave it idle for 5 minutes.`,
		`<li data-states="warm"> <div class="name">box`, `<li data-states="metered"> <div class="name">car`,
		`<div class="name">lamp <span class="badge">paused</span></div> <div class="meta"><span>Waiting (a &lt;new&gt; reason).`,
		`<li data-states="off"> <div class="name">attic`, `<li data-states="empty"> <div class="name">new <span class="badge">no model ready</span></div> <div class="meta"><span>It answers as soon as a model that this page can use is running on it. On a computer, <code>kinherd-node status</code> says why it is not.</span>`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("not on the page: %s", want)
		}
	}
	for _, no := range []string{"bob", "cam ", "battery; screen on", `value="big"`, `<div class="name">phone`, `<div class="name">mac`} {
		if strings.Contains(page, no) {
			t.Errorf("on the page: %s", no)
		}
	}
	if t.Failed() {
		t.Log(page)
	}
	if ks, _ := e.st.OwnerKeys(owner, true); len(ks) != 14 {
		t.Errorf("looking at the page made a row: %d", len(ks))
	}

	none, _ := creditsUser(e, "carol")
	if _, page := none.get("/account/try"); !strings.Contains(page, "You have no device yet") || !strings.Contains(page, "Other people's devices have no model for you here now.") || strings.Contains(page, "<fieldset") || strings.Contains(page, "try.js") {
		t.Errorf("without a device: %s", page)
	}
	away, dave := creditsUser(e, "dave")
	e.sealedNode(dave, "dave.pad", fakenode.Options{Protections: &protocol.Protections{RequireIdle: true, ScreenOff: true, Reason: "screen on"}})
	if _, page := away.get("/account/try"); !strings.Contains(page, "Waiting until its screen is off.") || !strings.Contains(page, "None of your devices can answer now") || strings.Contains(page, "no device yet") || strings.Contains(page, "try.js") {
		t.Errorf("with a waiting device only: %s", page)
	}
}

// A question may also go to somebody else's device, when the person switches that on: with its price first, charged once and never
// above the price they saw. Without the switch, and while an own device has the model, nothing is spent.
func TestTryAsksOthersForAChat(t *testing.T) {
	priv, trust := publisher(t)
	e := accountEnv(t, func(c *config.Config) {
		trust(c)
		c.Accounts.Registration = store.RegistrationOpen
		c.Market.Enabled, c.Market.PriceTable = true, true
		c.Market.MinPrice, c.Market.MaxPrice, c.Market.FeePercent = 1, 100, 0
	})
	installMarketLedger(e)
	e.pushTable(`{"version":"t1","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"models":{"stub-embed":1,"talk":3}}`)
	files := chatPkgFiles(t, priv, "talk", "1")
	if r := e.do("POST", "/v1/admin/packages", adminKey, tarBytes(files), "Content-Type", "application/x-tar"); r.status != 201 {
		t.Fatalf("upload: %d %s", r.status, r.body)
	}
	talk := fakenode.ChatModel("talk")
	talk.ManifestSHA256 = manifestSum(files)
	b, owner := creditsUser(e, "alice")
	e.grant(owner, "50")
	_, bob := creditsUser(e, "bob")
	_, page := b.get("/account/try")
	if strings.Contains(page, `role="switch"`) {
		t.Error("the switch shows although nobody offers a chat")
	}
	job, _ := e.sealedNode(bob, "bob.pc", fakenode.Options{Models: []protocol.Model{talk}})
	e.share("bob.pc", "talk")
	_, page = b.get("/account/try")
	lacks(t, "the page", text(page), "none of your own devices", "somebody else's device: talk", "Ask other people's devices too", "For credits, from 3. The owner of the device can read the question you send.",
		"Somebody else's device can answer a question for you, for credits: from 3 each time.", "When it costs credits, you see the price before anything is sent, and agree to it each time.", "has at most 400 tokens.", "You have no device yet")
	lacks(t, "the page", page, `data-others="A question costs 3 credits, a very long text more."`)
	if strings.Contains(page, "bob") || strings.Contains(page, "see the picture") || strings.Contains(page, `data-kind="labels"`) {
		t.Errorf("the page names a person, or pictures that nobody can look at: %s", page)
	}
	keys := func(model, more string) (int, []keyBundle) {
		t.Helper()
		res, body := b.get("/account/api/try/keys?model=" + model + more)
		var list struct{ Keys []keyBundle }
		_ = json.Unmarshal([]byte(body), &list)
		return res.StatusCode, list.Keys
	}
	chat := []byte(`{"messages":[{"role":"user","content":"hello there"}]}`)
	csrf := b.csrf("/account/try")
	for _, q := range [][2]string{{"talk", ""}, {"talk", "&others=0"}} {
		if st, ks := keys(q[0], q[1]); st != 404 || ks != nil {
			t.Errorf("keys of %v: %d %v", q, st, ks)
		}
		if st, m, _ := b.tryRunOn(csrf, q[0], q[1], "bob.pc", job, "application/json", chat); st != 404 {
			t.Errorf("run of %v: %d %v", q, st, m)
		}
	}
	st, ks := keys("talk", "&others=1")
	if st != 200 || len(ks) != 1 || fmt.Sprint(ks[0].Price["credits"]) != "map[L:48 M:12 S:3]" {
		t.Fatalf("keys: %d %+v", st, ks)
	}
	run := func(most string) (int, map[string]any, []byte) {
		return b.tryRunOn(csrf, "talk", "&others=1", ks[0].Node, job, "application/json", chat, "X-Max-Price", most)
	}
	if st, m, _ := run("2"); st != 402 || errOf(m) != "max_price_exceeded" {
		t.Errorf("above the price the person saw: %d %v", st, m)
	}
	if got := e.balance(owner).String(); got != "50" {
		t.Errorf("before an answer: %s", got)
	}
	if st, m, answer := run("3"); st != 200 || m["charged"] != 3.0 || !strings.Contains(string(answer), "echo: hello there") {
		t.Errorf("run: %d %v %s", st, m, answer)
	}
	if got := e.balance(owner).String(); got != "47" {
		t.Errorf("after one answer: %s", got)
	}
	c, carol := creditsUser(e, "carol")
	e.sealedNode(carol, "carol.tv", fakenode.Options{})
	_, page = c.get("/account/try")
	lacks(t, "the page of somebody with a device for pictures", text(page), "The owner of the device can see the picture or read the question you send.", "The place and the time that a photo holds stay in your browser.")
	priceInEachForm(t, page)
	e.sealedNode(owner, "alice.pc", fakenode.Options{Models: []protocol.Model{talk}})
	if st, ks := keys("talk", "&others=1"); st != 200 || ks[0].Node != "alice.pc" || ks[0].Price["own"] != true {
		t.Errorf("an own device comes first: %d %+v", st, ks)
	}
	if _, page := b.get("/account/try"); strings.Contains(page, `role="switch"`) {
		t.Error("an own device has the model, and the page offers other people's")
	}
}

// Whether a model has a form and is for credits is what the devices say that this person can get, not what any other device reports
// under the same id.
func TestTryGoesByTheDevicesOnOffer(t *testing.T) {
	priv, trust := publisher(t)
	e := accountEnv(t, func(c *config.Config) {
		trust(c)
		c.Accounts.Registration = store.RegistrationOpen
		c.Market.Enabled, c.Market.PriceTable = true, true
		c.Market.MinPrice, c.Market.MaxPrice = 1, 100
		c.Timeouts.RequestSec, c.OpenAI.ChatTimeoutSec = 1, 30
	})
	installMarketLedger(e)
	e.pushTable(`{"version":"t1","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"models":{"talk":3}}`)
	files := chatPkgFiles(t, priv, "talk", "1")
	if r := e.do("POST", "/v1/admin/packages", adminKey, tarBytes(files), "Content-Type", "application/x-tar"); r.status != 201 {
		t.Fatalf("upload: %d %s", r.status, r.body)
	}
	talk := fakenode.ChatModel("talk")
	talk.ManifestSHA256 = manifestSum(files)
	pictures := protocol.Model{ID: "talk", Version: "1", Task: "image-embedding", State: "loaded"}
	b, alice := creditsUser(e, "alice")
	e.grant(alice, "50")
	_, bob := creditsUser(e, "bob")
	_, carol := creditsUser(e, "carol")
	check := func(what string, listed bool, want ...string) {
		t.Helper()
		_, page := b.get("/account/try")
		if got := strings.Contains(page, `<option value="talk" data-others`); got != listed {
			t.Errorf("%s: on the page %v", what, got)
		}
		_, body := b.get("/account/api/try/keys?model=talk&others=1")
		var list struct{ Keys []struct{ Task string } }
		_ = json.Unmarshal([]byte(body), &list)
		var got []string
		for _, k := range list.Keys {
			got = append(got, k.Task)
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s: keys for %v, want %v: %s", what, got, want, body)
		}
	}
	e.sealedNode(carol, "a.carol", fakenode.Options{Models: []protocol.Model{pictures}}) // the first by its name
	job, _ := e.sealedNode(bob, "bob.pc", fakenode.Options{Models: []protocol.Model{talk}, Latency: 1500 * time.Millisecond})
	check("nothing offered", false)
	e.share("bob.pc", "talk")
	if mo, _, _ := e.srv.nodes.Model("talk"); mo.Task == protocol.TaskChat {
		t.Fatal("the other device does not come first")
	}
	check("a chat, and a device that is not offered", true, protocol.TaskChat)
	// the chat has the time limit of chats, which its answer needs here
	if st, m, answer := b.tryRunOn(b.csrf("/account/try"), "talk", "&others=1", "bob.pc", job, "application/json", []byte(`{"messages":[{"role":"user","content":"hello there"}]}`)); st != 200 || m["charged"] != 3.0 {
		t.Errorf("run: %d %v %s", st, m, answer)
	}
	e.list("bob.pc", "talk", 0, store.VisibilityPrivate)
	e.share("a.carol", "talk")
	check("offered for another task only", true, "image-embedding")
	e.sealedNode(alice, "alice.pc", fakenode.Options{Models: []protocol.Model{talk}})
	check("an own chat, and others for another task", false, protocol.TaskChat, "image-embedding")
}

// priceInEachForm: the switch is for every form, so each can get a price, also one whose models the person's own devices have now.
func priceInEachForm(t *testing.T, page string) {
	t.Helper()
	if forms, prices := strings.Count(page, "<form data-kind="), strings.Count(page, `aria-label="Price"`); forms < 2 || prices != forms {
		t.Errorf("%d forms, %d of them can show a price: %s", forms, prices, page)
	}
}

// Pictures go to somebody else's device under the rules of a chat, and a larger one costs what the page said for its size.
func TestTryAsksOthersForAPicture(t *testing.T) {
	e, b, owner, phone := tryEnv(t)
	e.pushTable(`{"version":"t2","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"models":{"stub-embed":10,"rare":10,"names":3,"odd":1}}`)
	_, page := b.get("/account/try")
	lacks(t, "the page of somebody with a device", text(page), "It costs 0 credits.", "Other people's devices have no more models for you here now. The market page shows what is on offer for credits.")
	_, bob := creditsUser(e, "bob")
	_, carol := creditsUser(e, "carol")
	model := func(id, task string) protocol.Model {
		return protocol.Model{ID: id, Version: "1", Task: task, Backend: "stub-cpu", State: "loaded"}
	}
	speed := func(device string, ms float64) fakenode.Options { // the dearer device is much faster, and still not the first
		return fakenode.Options{Device: protocol.Device{Manufacturer: "Example", Model: device, OS: "Android 14"},
			Benchmark: []protocol.BenchResult{{Model: "names", Version: "1", Backend: "stub-cpu", Status: "works", P50MS: &ms}}}
	}
	fast, slow := speed("Fast", 1), speed("Slow", 1000)
	fast.Models = []protocol.Model{model("names", "image-classification"), model("rare", "image-embedding"), model("odd", "speech")}
	slow.Models = []protocol.Model{model("names", "image-classification")}
	dear, _ := e.sealedNode(bob, "bob.tv", fast)
	cheap, _ := e.sealedNode(carol, "carol.tv", slow)
	e.share("bob.tv", "rare")
	_, page = b.get("/account/try")
	lacks(t, "the page with a model that compares two pictures", text(page), "For credits, from 20. The owner of the device can see the picture or read the question you send.",
		"An answer of somebody else's device has at most 400 tokens.")
	priceInEachForm(t, page)
	e.share("bob.tv", "names")
	e.share("bob.tv", "odd")
	e.list("carol.tv", "names", 2*credits.Unit, store.VisibilityMarket)

	_, page = b.get("/account/try")
	lacks(t, "the page", text(page), "It costs 0 credits. You can also use somebody else's device, for credits.", "For credits, from 2. The owner of the device can see the picture or read the question you send.",
		"phone: stub-embed somebody else's device: rare", "none of your own devices somebody else's device: names", "None of your own devices can do this now. Turn on Ask other people's devices too")
	lacks(t, "the page", page, `data-others="A picture costs 2 credits, or 8 if this page cannot make it small enough."`, `data-others="Each of the two pictures counts. One costs 10 credits, or 40 if this page cannot make it small enough."`)
	if strings.Contains(page, "odd") || strings.Contains(page, "carol") {
		t.Errorf("the page names a model without a form, or a person: %s", page)
	}

	csrf := b.csrf("/account/try")
	keys := func(query string) (int, string, []keyBundle) {
		t.Helper()
		res, body := b.get("/account/api/try/keys?model=" + query)
		var list struct{ Keys []keyBundle }
		_ = json.Unmarshal([]byte(body), &list)
		return res.StatusCode, res.Header.Get("X-Credits-Available"), list.Keys
	}
	for _, q := range []string{"names", "rare&others=0", "odd&others=1"} {
		if st, have, ks := keys(q); st != 404 || have != "" || ks != nil {
			t.Errorf("keys of %s: %d %q %v", q, st, have, ks)
		}
		id, more, _ := strings.Cut(q, "&")
		if st, m, _ := b.tryRunOn(csrf, id, "&"+more, "bob.tv", dear, "image/jpeg", []byte("x")); st != 404 {
			t.Errorf("run of %s: %d %v", q, st, m)
		}
	}
	small, photo := []byte("x"), bytes.Repeat([]byte("x"), 200<<10)
	have := 50.0
	for _, tc := range []struct {
		model, want, node string
		job               *ecdh.PrivateKey
		body              []byte
		price             float64
	}{
		{"names", `"labels"`, "carol.tv", cheap, small, 2}, {"names", `"labels"`, "carol.tv", cheap, photo, 8},
		{"rare", `"embedding"`, "bob.tv", dear, small, 10}, {"stub-embed", `"embedding"`, "alice.phone", phone, photo, 0},
	} {
		st, avail, ks := keys(fmt.Sprintf("%s&others=1&bytes=%d", tc.model, len(tc.body)+200))
		if st != 200 || tc.price > 0 && avail != fmt.Sprint(have) || len(ks) == 0 {
			t.Fatalf("keys of %s: %d %q %+v", tc.model, st, avail, ks)
		}
		run := func(most float64) (int, map[string]any, []byte) {
			return b.tryRunOn(csrf, tc.model, "&others=1", ks[0].Node, tc.job, "image/jpeg", tc.body, "X-Max-Price", fmt.Sprint(most))
		}
		if tc.price == 0 {
			if ks[0].Node != tc.node || ks[0].Price["own"] != true {
				t.Errorf("an own device comes first: %+v", ks)
			}
		} else if st, m, _ := run(tc.price - 1); st != 402 || errOf(m) != "max_price_exceeded" {
			t.Errorf("%s above the price the person saw: %d %v", tc.model, st, m)
		}
		if st, m, answer := run(tc.price); st != 200 || m["charged"] != tc.price || !strings.Contains(string(answer), tc.want) {
			t.Errorf("run of %s: %d %v %s", tc.model, st, m, answer)
		}
		if have -= tc.price; e.balance(owner).String() != fmt.Sprint(have) {
			t.Errorf("after %s: %s, want %v", tc.model, e.balance(owner), have)
		}
	}
}

// A device that a trusted group shares is free, also when it is on the market too, and comes before a cheaper one that is for sale.
func TestTryIsFreeInAGroup(t *testing.T) {
	e, b, owner, _ := tryEnv(t)
	e.pushTable(`{"version":"t2","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"models":{"rare":10}}`)
	_, bob := creditsUser(e, "bob")
	_, carol := creditsUser(e, "carol")
	rare := fakenode.Options{Models: []protocol.Model{{ID: "rare", Version: "1", Task: "image-embedding", Backend: "stub-cpu", State: "loaded"}}}
	job, id := e.sealedNode(bob, "bob.tv", rare)
	e.sealedNode(carol, "carol.tv", rare)
	e.share("bob.tv", "rare")
	e.list("carol.tv", "rare", 2*credits.Unit, store.VisibilityMarket)
	g, err := e.st.CreateGroup(bob, "Family")
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(e.st.InviteToGroup(bob, g.ID, "alice"), e.st.AnswerGroupInvite(owner, g.ID, true), e.st.ShareNode(bob, g.ID, id, []string{"*"})); err != nil {
		t.Fatal(err)
	}
	_, page := b.get("/account/try")
	lacks(t, "the page", page, `data-others="It is shared with you in a group. It costs 0 credits."`)
	lacks(t, "the page", text(page), "You can also use somebody else's device.", "Ask other people's devices too Free when it is shared with you in a group. The owner of the device can see the picture or read the question you send.")
	if strings.Contains(page, "For credits") || strings.Contains(page, "you see the price") || strings.Contains(page, "bob") {
		t.Errorf("the page speaks of a price, or names a person: %s", page)
	}
	run := func() (int, map[string]any, []byte) {
		return b.tryRunOn(b.csrf("/account/try"), "rare", "&others=1", "bob.tv", job, "image/jpeg", []byte("x"), "X-Max-Price", "0")
	}
	_, body := b.get("/account/api/try/keys?model=rare&others=1")
	var list struct{ Keys []keyBundle }
	if err := json.Unmarshal([]byte(body), &list); err != nil || len(list.Keys) != 2 || list.Keys[0].Node != "bob.tv" || list.Keys[0].Price["shared"] != true {
		t.Fatalf("keys: %v %s", err, body)
	}
	if st, m, answer := run(); st != 200 || m["charged"] != 0.0 || !strings.Contains(string(answer), `"embedding"`) {
		t.Errorf("run: %d %v %s", st, m, answer)
	}
	if err := e.st.UnshareNode(bob, g.ID, id); err != nil { // after the page looked for a device
		t.Fatal(err)
	}
	if st, m, _ := run(); st == 200 {
		t.Errorf("no longer shared, and nobody agreed to a price: %v", m)
	}
	if got := e.balance(owner).String(); got != "50" {
		t.Errorf("balance: %s", got)
	}
}

// On a hub without credits the switch does not exist, and asking for it changes nothing.
func TestTryHasNoSwitchWithoutCredits(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) {
		c.Accounts.Registration, c.Market.Enabled = store.RegistrationOpen, true
	})
	b, _ := creditsUser(e, "alice")
	_, bob := creditsUser(e, "bob")
	e.sealedNode(bob, "bob.tv", fakenode.Options{})
	e.share("bob.tv", "stub-embed")
	if res, body := b.get("/account/api/try/keys?model=stub-embed&others=1"); res.StatusCode != 404 {
		t.Errorf("keys: %d %s", res.StatusCode, body)
	}
	if _, page := b.get("/account/try"); strings.Contains(page, `role="switch"`) || strings.Contains(page, "/public/market") {
		t.Errorf("the page speaks of the market: %s", page)
	}
}
