// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/ticket"
)

// adminKeyFor creates a client key for owner through the admin API and returns its id and secret.
func (e *env) adminKeyFor(owner int64, body string) (int64, string) {
	e.t.Helper()
	r := e.do("POST", fmt.Sprintf("/v1/admin/owners/%d/keys", owner), adminKey, []byte(body))
	if r.status != 201 {
		e.t.Fatalf("create key: %d %s", r.status, r.body)
	}
	var a struct {
		Key    store.Key
		Secret string
	}
	_ = json.Unmarshal(r.body, &a)
	return a.Key.ID, a.Secret
}

// A key's spend cap holds for relay runs and route calls; another account's device gets no ticket (relay only).
func TestBudgetRelayAndRoute(t *testing.T) {
	e := newMarketEnv(t, nil)
	bob := e.owner("bob")
	e.directNode("tv", "", fakenode.Options{Direct: &protocol.Direct{Endpoints: []string{"https://192.168.100.3:9443"}, CertSha256: certA,
		Subnets: []string{"192.168.100.0/24"}}})
	e.list("tv", "stub-embed", 1000, store.VisibilityMarket) // 0.001 per request
	_ = e.st.Grant(bob, 10_000_000, "g", "")
	r := e.do("POST", fmt.Sprintf("/v1/admin/owners/%d/keys", bob), adminKey, []byte(`{"name":"bob-app","maxBudget":"0.0035","budgetPeriod":"daily","reach":"market"}`))
	if r.status != 201 || !strings.Contains(string(r.body), `"limits":{"maxBudget":0.0035,"budgetPeriod":"daily","tpmLimit":0}`) {
		t.Fatalf("create: %d %s", r.status, r.body)
	}
	var created struct {
		Key    store.Key
		Secret string
	}
	_ = json.Unmarshal(r.body, &created)
	key := created.Secret

	if r, a := e.run(key); r.status != 200 || a.Charged != 0.001 {
		t.Fatalf("relay: %d %s", r.status, r.body)
	}
	// Another account's device is relay only: the route answer has no ticket for it and reserves nothing.
	r, a := e.route(key, `{"model":"stub-embed","client":{"addrs":["192.168.100.78"]}}`)
	if r.status != 200 || len(directNodes(a)) != 0 || len(a.Candidates) != 1 || a.Candidates[0].Type != "relay" ||
		a.DirectUnavailable != "no_node_near" {
		t.Fatalf("route: %d %s", r.status, r.body)
	}
	for range 2 { // 0.0025 left: two more relay runs
		if r, a := e.run(key); r.status != 200 || a.Charged != 0.001 {
			t.Fatalf("relay: %d %s", r.status, r.body)
		}
	}
	// 0.0005 left: relay and route are refused with a reset time.
	r, _ = e.run(key)
	if r.status != 402 || errCode(t, r) != "budget_exceeded" || r.header.Get("Retry-After") == "" ||
		!strings.Contains(string(r.body), "key bob-app daily budget of 0.0035 credits") || !strings.Contains(string(r.body), "resets at") {
		t.Fatalf("over budget: %d %v %s", r.status, r.header, r.body)
	}
	if r, _ := e.route(key, `{"model":"stub-embed","client":{"addrs":["192.168.100.78"]}}`); r.status != 402 || errCode(t, r) != "budget_exceeded" {
		t.Fatalf("route over budget: %d %s", r.status, r.body)
	}
	// The report shows the spend (captured + reserved) of the window.
	r = e.do("GET", fmt.Sprintf("/v1/admin/owners/%d/budget", bob), adminKey, nil)
	if r.status != 200 || !strings.Contains(string(r.body), `"name":"bob-app"`) || !strings.Contains(string(r.body), `"spent":0.003`) ||
		!strings.Contains(string(r.body), `"remaining":0.0005`) {
		t.Fatalf("report: %d %s", r.status, r.body)
	}
	if r := e.do("GET", "/v1/budget", key, nil); r.status != 200 || !strings.Contains(string(r.body), `"spent":0.003`) {
		t.Fatalf("own report: %d %s", r.status, r.body)
	}
	if r := e.do("GET", fmt.Sprintf("/v1/admin/keys/%d/limits", created.Key.ID), adminKey, nil); r.status != 200 ||
		!strings.Contains(string(r.body), `"percent":85.71`) {
		t.Fatalf("limits: %d %s", r.status, r.body)
	}
	// Raising the cap lets it spend again at once; the dashboard shows it.
	if r := e.do("PUT", fmt.Sprintf("/v1/admin/keys/%d/limits", created.Key.ID), adminKey, []byte(`{"maxBudget":1}`)); r.status != 200 {
		t.Fatalf("raise: %d %s", r.status, r.body)
	}
	if r, _ := e.run(key); r.status != 200 {
		t.Fatalf("after raise: %d %s", r.status, r.body)
	}
	if r := e.do("PUT", fmt.Sprintf("/v1/admin/keys/%d/limits", created.Key.ID), adminKey, []byte(`{"budgetPeriod":"yearly"}`)); r.status != 400 {
		t.Fatalf("bad period: %d %s", r.status, r.body)
	}
	if m := string(e.do("GET", "/metrics", adminKey, nil).body); !strings.Contains(m, `aigateway_budget_denied_total{scope="key"} 2`) {
		t.Fatalf("denial metric missing:\n%s", m)
	}
	e.ledgerOK()
}

// Teams: CRUD, key assignment and reports never cross owners; key ∩ team model access.
func TestTeamsAPICrossOwner(t *testing.T) {
	e := newEnv(t, nil)
	bob, eve := e.owner("bob"), e.owner("eve")
	e.directNode("tv", e.ownerKey("tv", "node", bob), fakenode.Options{}) // bob's own node: free for bob's keys
	bobID, bobKey := e.adminKeyFor(bob, `{"name":"bob-app"}`)
	eveID, eveKey := e.adminKeyFor(eve, `{"name":"eve-app"}`)

	r := e.do("POST", fmt.Sprintf("/v1/admin/owners/%d/teams", bob), adminKey, []byte(`{"name":"ml","maxBudget":1,"budgetPeriod":"monthly","ratePerMinute":100,"models":["other-*"]}`))
	if r.status != 201 {
		t.Fatalf("create team: %d %s", r.status, r.body)
	}
	var tr struct{ Team store.Team }
	_ = json.Unmarshal(r.body, &tr)
	tid := tr.Team.ID
	if r := e.do("POST", fmt.Sprintf("/v1/admin/owners/%d/teams", bob), adminKey, []byte(`{"name":"ml"}`)); r.status != 409 {
		t.Fatalf("duplicate: %d", r.status)
	}
	if r := e.do("POST", fmt.Sprintf("/v1/admin/owners/%d/teams", bob), adminKey, []byte(`{"name":"x","bogus":1}`)); r.status != 400 {
		t.Fatalf("unknown field: %d", r.status)
	}
	// Bob's team under eve's path is absent, for every method; nor can eve's key join it.
	base := fmt.Sprintf("/v1/admin/owners/%d/teams/%d", eve, tid)
	for _, c := range []struct{ method, path, body string }{
		{"GET", base, ""}, {"PATCH", base, `{"maxBudget":1000}`}, {"DELETE", base, ""},
		{"PUT", fmt.Sprintf("%s/keys/%d", base, eveID), ""},
		{"PUT", fmt.Sprintf("/v1/admin/owners/%d/teams/%d/keys/%d", bob, tid, eveID), ""}, // eve's key under bob
	} {
		var b []byte
		if c.body != "" {
			b = []byte(c.body)
		}
		if r := e.do(c.method, c.path, adminKey, b); r.status != 404 || strings.Contains(string(r.body), `"ml"`) {
			t.Errorf("%s %s: %d %s", c.method, c.path, r.status, r.body)
		}
	}
	if r := e.do("PUT", fmt.Sprintf("/v1/admin/keys/%d/limits", eveID), adminKey, []byte(fmt.Sprintf(`{"team":%d}`, tid))); r.status != 400 {
		t.Fatalf("eve key into bob team: %d %s", r.status, r.body)
	}
	if r := e.do("POST", fmt.Sprintf("/v1/admin/owners/%d/keys", eve), adminKey, []byte(fmt.Sprintf(`{"name":"eve-2","team":%d}`, tid))); r.status != 400 {
		t.Fatalf("new eve key into bob team: %d %s", r.status, r.body)
	}
	if tm, _ := e.st.Team(bob, tid); tm.MaxBudget == nil || *tm.MaxBudget != 1_000_000 {
		t.Fatalf("team changed through eve's path: %+v", tm)
	}
	if r := e.do("PUT", fmt.Sprintf("/v1/admin/owners/%d/teams/%d/keys/%d", bob, tid, bobID), adminKey, nil); r.status != 200 {
		t.Fatalf("assign: %d %s", r.status, r.body)
	}
	// Owner-scoped reads: a client key sees only its own owner's teams and spend, whatever ?owner= says.
	for _, path := range []string{"/v1/teams", "/v1/budget"} {
		r := e.do("GET", fmt.Sprintf("%s?owner=%d", path, bob), eveKey, nil)
		if r.status != 200 || strings.Contains(string(r.body), "ml") || strings.Contains(string(r.body), "bob-app") ||
			!strings.Contains(string(r.body), fmt.Sprintf(`"owner":%d`, eve)) {
			t.Errorf("eve %s: %d %s", path, r.status, r.body)
		}
		if r := e.do("GET", path, bobKey, nil); r.status != 200 || !strings.Contains(string(r.body), `"ml"`) {
			t.Errorf("bob %s: %d %s", path, r.status, r.body)
		}
	}
	if r := e.do("GET", fmt.Sprintf("/v1/admin/owners/%d/teams", bob), bobKey, nil); r.status != 403 {
		t.Fatalf("client key on admin API: %d", r.status)
	}
	// The team allows only other-*: bob's "*" key loses stub-embed (404 like a missing model).
	if r, _ := e.run(bobKey); r.status != 404 || errCode(t, r) != "model_not_found" {
		t.Fatalf("team allow-list: %d %s", r.status, r.body)
	}
	if r := e.do("PATCH", fmt.Sprintf("/v1/admin/owners/%d/teams/%d", bob, tid), adminKey, []byte(`{"models":["stub-*"]}`)); r.status != 200 {
		t.Fatalf("patch: %d %s", r.status, r.body)
	}
	if r, _ := e.run(bobKey); r.status != 200 {
		t.Fatalf("after widening: %d %s", r.status, r.body)
	}
	// The dashboard's Keys page shows owner, team and budget.
	if page := e.dashboardKeys(); !strings.Contains(page, "· ml") || !strings.Contains(page, "Budget (spent / max)") {
		t.Fatalf("dashboard lacks team/budget:\n%s", page)
	}
	if r := e.do("DELETE", fmt.Sprintf("/v1/admin/owners/%d/teams/%d", bob, tid), adminKey, nil); r.status != 200 {
		t.Fatalf("delete: %d", r.status)
	}
	if l, _ := e.st.KeyLimitsOf(bobID); l.Team != 0 {
		t.Fatalf("key still in deleted team: %+v", l)
	}
}

// dashboardKeys logs in to the dashboard and returns the Keys page.
func (e *env) dashboardKeys() string {
	e.t.Helper()
	_, page, _ := login(e.t, e).get("/admin/keys")
	return page
}

// tokenNode answers every run with an embedding and a token count.
func tokenNode(in, out int64) func(*websocket.Conn, protocol.Run) (protocol.Result, bool) {
	return func(_ *websocket.Conn, run protocol.Run) (protocol.Result, bool) {
		body := fmt.Sprintf(`{"model":{"id":%q,"version":"1"},"output":{"embedding":[0.5,0.25]},"ms":1}`, run.Model)
		return protocol.Result{Type: protocol.TypeResult, ID: run.ID, Status: 200, Body: json.RawMessage(body),
			Usage: &protocol.Usage{InputTokens: in, OutputTokens: out}}, true
	}
}

func TestTokenUsageAndLimits(t *testing.T) {
	e := newEnv(t, nil)
	e.node("txt", fakenode.Options{Models: textModel(), Handle: tokenNode(7, 0)})
	id, key := e.adminKeyFor(store.HomeOwner, `{"name":"app","tpmLimit":20}`)
	r := e.do("POST", "/openai/v1/embeddings", key, []byte(`{"model":"stub-text","input":["hello","world"]}`))
	if r.status != 200 || !strings.Contains(string(r.body), `"usage":{"prompt_tokens":14,"total_tokens":14}`) {
		t.Fatalf("openai usage: %d %s", r.status, r.body)
	}
	r = e.do("POST", "/v1/models/stub-text/run", key, []byte("hello"))
	if r.status != 200 || !strings.Contains(string(r.body), `"usage":{"input_tokens":7,"output_tokens":0,"total_tokens":7}`) {
		t.Fatalf("native usage: %d %s", r.status, r.body)
	}
	// 21 tokens ≥ 20 in the last minute: refused until the window moves.
	r = e.do("POST", "/v1/models/stub-text/run", key, []byte("hello"))
	if r.status != 429 || errCode(t, r) != "token_rate_limited" || r.header.Get("Retry-After") == "" {
		t.Fatalf("tpm: %d %s", r.status, r.body)
	}
	if r := e.do("GET", fmt.Sprintf("/v1/admin/keys/%d/limits", id), adminKey, nil); !strings.Contains(string(r.body), `"tokensLastMinute":21`) {
		t.Fatalf("limits: %s", r.body)
	}
	if m := string(e.do("GET", "/metrics", adminKey, nil).body); !strings.Contains(m, `aigateway_tokens_total{node="txt",kind="input"} 21`) {
		t.Fatalf("token metric:\n%s", m)
	}
	// A vision model without usage counts nothing and reports 0 tokens.
	e.node("cam", fakenode.Options{})
	other := e.key("other", "client", []string{"*"}, 0)
	if r := e.do("POST", "/v1/models/stub-embed/run", other, jpegBytes(t)); r.status != 200 || strings.Contains(string(r.body), `"usage"`) {
		t.Fatalf("vision: %d %s", r.status, r.body)
	}
}

// Node-reported usage is the node's word: a seller's node can never fill a buyer's token window with one
// report, and no report counts more than tokens.maxPerRequest.
func TestTokenUsageTrust(t *testing.T) {
	e := newMarketEnv(t, func(c *config.Config) { c.Tokens.MaxPerRequest = 50 })
	bob := e.owner("bob")
	e.node("seller", fakenode.Options{Models: textModel(), Handle: tokenNode(1_000_000, 0)}) // home's node, lies about usage
	e.list("seller", "stub-text", 1000, store.VisibilityMarket)
	_ = e.st.Grant(bob, 1_000_000, "g", "")
	_, buyer := e.adminKeyFor(bob, `{"name":"buyer","tpmLimit":100,"reach":"market"}`)
	for i := 0; i < 3; i++ {
		if r := e.do("POST", "/v1/models/stub-text/run", buyer, []byte("hi")); r.status != 200 {
			t.Fatalf("run %d: %d %s", i, r.status, r.body)
		}
	}
	if n := e.srv.Auth().TokensLastMinute("buyer"); n != 75 { // 3 × 100/4
		t.Fatalf("foreign node counted %d tokens", n)
	}
	// The home owner's own key on its own node: trusted, but still capped per report.
	_, own := e.adminKeyFor(store.HomeOwner, `{"name":"own","tpmLimit":1000}`)
	e.do("POST", "/v1/models/stub-text/run", own, []byte("hi"))
	if n := e.srv.Auth().TokensLastMinute("own"); n != 50 {
		t.Fatalf("own node counted %d tokens", n)
	}
	// Usage never changes what is charged.
	if b := e.balance(bob); b != 1_000_000-3*1000 {
		t.Fatalf("balance %s", b)
	}
}

func TestWebhookErrorsHideURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	u := srv.URL + "/services/T000/B000/secret-token"
	srv.Close() // connection refused
	_, err := webhookClient(true).Post(u, "application/json", strings.NewReader("{}"))
	if err == nil || !strings.Contains(err.Error(), "secret-token") {
		t.Fatalf("expected a url.Error with the URL: %v", err)
	}
	if s := errString(err); s == "" || strings.Contains(s, "secret-token") || strings.Contains(s, "/services/") {
		t.Fatalf("logged error leaks the webhook URL: %q", s)
	}
	if m := maskURL(u); strings.Contains(m, "secret") || strings.Contains(m, "T000") {
		t.Fatalf("mask %q", m)
	}
}

// Direct uses may report tokens too; they count against the key's token limit.
func TestDirectUsageTokens(t *testing.T) {
	e := newEnv(t, nil)
	out := make(chan any, 2)
	e.directNode("tv", "", fakenode.Options{Outbox: out, Direct: &protocol.Direct{Endpoints: []string{"https://192.168.100.3:9443"}, CertSha256: certA,
		Subnets: []string{"192.168.100.0/24"}}})
	_, key := e.adminKeyFor(store.HomeOwner, `{"name":"app","tpmLimit":100}`)
	_, a := e.route(key, `{"model":"stub-embed","client":{"addrs":["192.168.100.78"]}}`)
	if len(directNodes(a)) != 1 {
		t.Fatalf("no direct candidate: %+v", a)
	}
	p, _, _, _ := ticket.Parse(a.Candidates[0].Ticket)
	out <- protocol.DirectUsage{Type: protocol.TypeDirectUse, Items: []protocol.DirectUsageItem{{Jti: p.Jti, Seq: 1, Model: "stub-embed", Status: 200, MS: 3,
		Usage: &protocol.Usage{InputTokens: 60, OutputTokens: 40}}}}
	waitFor(t, "tokens", func() bool { return e.srv.Auth().TokensLastMinute("app") == 100 })
	if r, _ := e.route(key, `{"model":"stub-embed","client":{"addrs":["192.168.100.78"]}}`); r.status != 429 || errCode(t, r) != "token_rate_limited" {
		t.Fatalf("after direct tokens: %d %s", r.status, r.body)
	}
}

type hookSink struct {
	mu     sync.Mutex
	bodies []string
	fail   int // answer 500 to the first fail requests
}

func (h *hookSink) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.fail > 0 {
		h.fail--
		w.WriteHeader(500)
		return
	}
	h.bodies = append(h.bodies, string(b))
}

func (h *hookSink) got() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string{}, h.bodies...)
}

func TestBudgetAlerts(t *testing.T) {
	e := newMarketEnv(t, func(c *config.Config) { c.Alerts.AllowPrivateWebhooks = true }) // the sink listens on 127.0.0.1
	e.srv.alerts.backoff = 10 * time.Millisecond
	sink := &hookSink{fail: 1} // the first delivery fails once and is retried
	hook := httptest.NewServer(sink)
	defer hook.Close()
	bob := e.owner("bob")
	e.node("tv", fakenode.Options{})
	e.list("tv", "stub-embed", 1000, store.VisibilityMarket)
	_ = e.st.Grant(bob, 1_000_000, "g", "")
	_, key := e.adminKeyFor(bob, `{"name":"bob-app","maxBudget":"0.002","budgetPeriod":"monthly","reach":"market"}`)
	r := e.do("PUT", fmt.Sprintf("/v1/admin/owners/%d/alerts", bob), adminKey, []byte(`{"thresholds":[50,100],"webhookUrl":"`+hook.URL+`/T000/secret","format":"slack"}`))
	if r.status != 200 || strings.Contains(string(r.body), "secret") || !strings.Contains(string(r.body), `"webhookSet":true`) {
		t.Fatalf("alerts config: %d %s", r.status, r.body)
	}
	for i := 0; i < 3; i++ { // 50 %, 100 %, then refused (no new threshold)
		e.run(key)
	}
	waitFor(t, "two webhooks", func() bool { return len(sink.got()) == 2 })
	time.Sleep(100 * time.Millisecond)
	got := sink.got()
	if len(got) != 2 || !strings.Contains(strings.Join(got, "\n"), "reached 50% of its monthly budget") ||
		!strings.Contains(strings.Join(got, "\n"), "reached 100%") || !strings.HasPrefix(got[0], `{"text":`) {
		t.Fatalf("webhooks: %q", got)
	}
	// Each threshold fires once per window: more refusals and checks change nothing.
	e.run(key)
	e.srv.alerts.check(context.Background(), keyIDByName(t, e, "bob-app"))
	time.Sleep(100 * time.Millisecond)
	if len(sink.got()) != 2 {
		t.Fatalf("repeated alerts: %q", sink.got())
	}
	m := string(e.do("GET", "/metrics", adminKey, nil).body)
	for _, want := range []string{`aigateway_budget_alerts_total{scope="key",threshold="50"} 1`, `aigateway_budget_alerts_total{scope="key",threshold="100"} 1`,
		`aigateway_budget_alert_webhooks_total{result="ok"} 2`} {
		if !strings.Contains(m, want) {
			t.Errorf("metrics lack %s", want)
		}
	}
	e.st.Flush()
	en, _, _ := e.st.AuditPage(100, 0, "bob-app", "")
	if countSource(en, store.SourceBudgetAlert) != 2 {
		t.Fatalf("audit: %+v", en)
	}
	// Alert entries never count as requests.
	u, _ := e.st.UsageSince(store.Day(time.Now()))
	for _, x := range u {
		if x.Model == "" && x.Key == "bob-app" {
			t.Fatalf("alert counted as usage: %+v", x)
		}
	}
}

func keyIDByName(t *testing.T, e *env, name string) int64 {
	t.Helper()
	ks, _ := e.st.ListKeys(false)
	for _, k := range ks {
		if k.Name == name {
			return k.ID
		}
	}
	t.Fatalf("no key %s", name)
	return 0
}

func TestWebhookURLValidation(t *testing.T) {
	e := newEnv(t, nil)
	bob := e.owner("bob")
	for _, u := range []string{"http://hooks.example.com/x", "https://127.0.0.1/x", "https://localhost/x", "https://10.1.2.3/x", "https://[::1]/x",
		"https://169.254.169.254/latest", "https://user:pw@1.1.1.1/x", "https://[fd00::1]/", "https://100.64.0.1/", "https://hub.internal/x",
		"https://router/x", "ftp://1.1.1.1/x", "/relative"} {
		r := e.do("PUT", fmt.Sprintf("/v1/admin/owners/%d/alerts", bob), adminKey, []byte(`{"webhookUrl":"`+u+`"}`))
		if r.status != 400 {
			t.Errorf("%s accepted: %d %s", u, r.status, r.body)
		}
	}
	// A public IP literal is fine (no lookup needed); an empty URL removes the webhook.
	for _, u := range []string{"https://1.1.1.1/hook", ""} {
		if r := e.do("PUT", fmt.Sprintf("/v1/admin/owners/%d/alerts", bob), adminKey, []byte(`{"webhookUrl":"`+u+`"}`)); r.status != 200 {
			t.Errorf("%q refused: %d %s", u, r.status, r.body)
		}
	}
	for a, want := range map[string]bool{"8.8.8.8": true, "2606:4700::1111": true, "::ffff:10.0.0.1": false, "192.168.1.1": false, "0.0.0.0": false,
		"224.0.0.1": false, "fe80::1": false} {
		if publicAddr(netip.MustParseAddr(a)) != want {
			t.Errorf("publicAddr(%s) != %v", a, want)
		}
	}
	// The delivery client refuses private addresses at connect time too (DNS rebinding).
	c := webhookClient(false)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	if _, err := c.Post(srv.URL, "application/json", strings.NewReader("{}")); err == nil {
		t.Fatal("webhook client reached 127.0.0.1")
	}
}
