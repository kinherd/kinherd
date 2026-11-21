// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/nodes"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/ticket"
)

const certA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// directNode connects a fake node with a direct advertisement and waits until the hub lists it. It returns a
// function that disconnects it.
func (e *env) directNode(name, token string, o fakenode.Options) context.CancelFunc {
	e.t.Helper()
	if token == "" {
		token = e.key(name, "node", nil, 0)
	}
	o.HubURL, o.Token = e.ts.URL, token
	if o.Models == nil {
		o.Models = fakenode.DefaultModels()
	}
	ctx, cancel := context.WithCancel(context.Background())
	e.t.Cleanup(cancel)
	go func() { _ = fakenode.Run(ctx, o) }()
	waitFor(e.t, "node "+name, func() bool {
		for _, n := range e.srv.Nodes().Snapshot() {
			if n.Name == name {
				return true
			}
		}
		return false
	})
	return cancel
}

type routeAnswer struct {
	Model             struct{ ID, Version string }
	Reusable          bool
	DirectUnavailable string
	DirectRetryAfter  int
	Candidates        []struct {
		Type, Node, URL, CertSha256, Ticket, ExpiresAt, Match string
		ReceiptKey                                            string
		Uses                                                  int
		Price                                                 struct {
			Credits float64
			Listing *int64
			Own     bool
		}
	}
}

func (e *env) route(key, body string, hdr ...string) (resp, routeAnswer) {
	e.t.Helper()
	r := e.do("POST", "/v1/route", key, []byte(body), hdr...)
	var a routeAnswer
	if r.status == 200 {
		if err := json.Unmarshal(r.body, &a); err != nil {
			e.t.Fatal(err)
		}
	}
	return r, a
}

func (e *env) ticketVerifier(node string) *ticket.Verifier {
	e.t.Helper()
	r := e.do("GET", "/v1/admin/tickets", adminKey, nil)
	var tk struct {
		TicketKeys []protocol.TicketKey
	}
	if err := json.Unmarshal(r.body, &tk); err != nil || len(tk.TicketKeys) == 0 {
		e.t.Fatalf("ticket keys: %d %s", r.status, r.body)
	}
	keys := map[string]ed25519.PublicKey{}
	for _, k := range tk.TicketKeys {
		b, _ := base64.StdEncoding.DecodeString(k.PublicKey)
		keys[k.KeyID] = b
	}
	return &ticket.Verifier{Node: node, Keys: keys}
}

func directNodes(a routeAnswer) []string {
	var out []string
	for _, c := range a.Candidates {
		if c.Type == "direct" {
			out = append(out, c.Node+"|"+c.Match+"|"+c.URL)
		}
	}
	return out
}

func TestRouteCandidates(t *testing.T) {
	e := newEnv(t, nil)
	stop := e.directNode("phone", "", fakenode.Options{Direct: &protocol.Direct{Endpoints: []string{"https://phone.local:9443", "https://192.168.10.2:9443/"},
		CertSha256: strings.ToUpper(certA[:2]) + ":" + certA[2:], Subnets: []string{"192.168.10.0/24"}}})
	e.directNode("tv", "", fakenode.Options{Direct: &protocol.Direct{Endpoints: []string{"https://10.0.0.5:9443"}, CertSha256: certA,
		Subnets: []string{"10.0.0.0/24"}}})
	e.directNode("relay-only", "", fakenode.Options{})
	e.directNode("other", "", fakenode.Options{Models: textModel(), Direct: &protocol.Direct{Endpoints: []string{"https://192.168.10.3"}, CertSha256: certA,
		Subnets: []string{"192.168.10.0/24"}}})
	// A pending node on the client's subnet is never a candidate.
	a := pairWithCode(t, e, "pending-tv")
	e.directNode("pending-tv", a.NodeToken, fakenode.Options{Direct: &protocol.Direct{Endpoints: []string{"https://192.168.10.9"}, CertSha256: certA,
		Subnets: []string{"192.168.10.0/24"}}})

	key := e.key("app", "client", []string{"stub-embed"}, 100000) // headroom for 2 × 100 reserved uses per call
	far := []string{"X-Forwarded-For", "198.51.100.23"}           // not the nodes' public IP (127.0.0.1)
	body := `{"model":"stub-embed","client":{"addrs":["192.168.10.78"]}}`

	// From another public IP (cross-site): asserting a LAN address is not enough.
	r, ans := e.route(key, body, far...)
	if r.status != 200 {
		t.Fatalf("route: %d %s", r.status, r.body)
	}
	if len(ans.Candidates) != 1 || ans.Candidates[0].Type != "relay" || ans.Candidates[0].URL != e.ts.URL+"/v1/models/stub-embed/run" ||
		ans.DirectUnavailable != "no_node_near" || ans.DirectRetryAfter != 0 {
		t.Fatalf("cross-site candidates: %+v", ans)
	}
	if ans.Model.ID != "stub-embed" || ans.Model.Version != "1" {
		t.Fatalf("model: %+v", ans.Model)
	}

	// Same site (the route comes from the nodes' public IP): the subnet match first, then the same-site node;
	// only endpoints inside the node's matching subnet (never host names).
	_, ans = e.route(key, body)
	if got := strings.Join(directNodes(ans), ","); got != "phone|subnet|https://192.168.10.2:9443,tv|site|https://10.0.0.5:9443" {
		t.Fatalf("same site: %s", got)
	}
	if last := ans.Candidates[len(ans.Candidates)-1]; last.Type != "relay" {
		t.Fatalf("relay not last: %+v", last)
	}
	c := ans.Candidates[0]
	if c.CertSha256 != certA {
		t.Fatalf("cert: %+v", c)
	}
	exp, err := time.Parse(time.RFC3339, c.ExpiresAt)
	if err != nil || time.Until(exp) > ticket.Lifetime+time.Second || time.Until(exp) < ticket.Lifetime-5*time.Second {
		t.Fatalf("expiresAt %q", c.ExpiresAt)
	}
	v := e.ticketVerifier("phone")
	pl, err := v.Verify(c.Ticket, "stub-embed")
	if err != nil {
		t.Fatal(err)
	}
	// Multi-use: good for direct.ticketUses (100) requests, bounded by the key's rate headroom.
	if pl.Cn != "app" || pl.Sub == "" || pl.Sub == "0" || pl.Ver != "1" || pl.Exp-pl.Iat != 60 || len(pl.Jti) != 32 || pl.Uses != 100 ||
		c.Uses != 100 || !ans.Reusable || pl.Price != 0 || !c.Price.Own || pl.Rpk != "" || c.ReceiptKey != "" { // free: no receipts
		t.Fatalf("payload %+v candidate %+v", pl, c)
	}
	for i := 2; i <= pl.Uses; i++ {
		if _, seq, err := v.Use(c.Ticket, "stub-embed"); err != nil || seq != i {
			t.Fatalf("use %d: %d %v", i, seq, err)
		}
	}
	if _, err := v.Verify(c.Ticket, "stub-embed"); err == nil {
		t.Fatal("use beyond uses accepted")
	}
	// Client-asserted subnets never select a node, and over-wide ones are refused.
	_, ans = e.route(key, `{"model":"stub-embed","client":{"subnets":["10.0.0.0/16","192.168.0.0/16"]}}`, far...)
	if len(directNodes(ans)) != 0 {
		t.Fatalf("client subnets selected nodes: %v", directNodes(ans))
	}
	for _, wide := range []string{"0.0.0.0/0", "10.0.0.0/8", "::/0", "2001:db8::/32"} {
		if r, _ := e.route(key, `{"model":"stub-embed","client":{"subnets":["`+wide+`"]}}`); r.status != 400 {
			t.Fatalf("subnet %s: %d", wide, r.status)
		}
	}
	// Elsewhere: relay only.
	_, ans = e.route(key, `{"model":"stub-embed","client":{"addrs":["172.16.0.4"]}}`, far...)
	if len(ans.Candidates) != 1 || ans.Candidates[0].Type != "relay" {
		t.Fatalf("far away: %+v", ans.Candidates)
	}
	// Version filter.
	if r, _ := e.route(key, `{"model":"stub-embed","version":"9"}`); r.status != 404 {
		t.Fatalf("unknown version: %d", r.status)
	}
	// Scope: a model outside the key's scope looks missing.
	if r, _ := e.route(key, `{"model":"stub-text","client":{"addrs":["192.168.10.78"]}}`, far...); r.status != 404 || errCode(t, r) != "model_not_found" {
		t.Fatalf("out of scope: %d %s", r.status, r.body)
	}
	// Only client keys get tickets; bad bodies are 400.
	if r, _ := e.route(adminKey, body); r.status != 403 {
		t.Fatalf("admin: %d", r.status)
	}
	if r, _ := e.route(e.key("n2", "node", nil, 0), body); r.status != 403 {
		t.Fatalf("node key: %d", r.status)
	}
	for _, b := range []string{`{}`, `{"model":"stub-embed","client":{"addrs":["nope"]}}`, `{"model":"stub-embed","client":{"subnets":["1.2.3.4"]}}`, `[`} {
		if r, _ := e.route(key, b); r.status != 400 {
			t.Fatalf("%s: %d", b, r.status)
		}
	}
	if r := e.do("GET", "/v1/route", key, nil); r.status != 405 {
		t.Fatalf("GET: %d", r.status)
	}

	// Direct endpoints are shown to the admin only, not to nodes:read client keys.
	reader := e.key("reader", "client", []string{"*", ScopeNodesRead}, 0)
	if r := e.do("GET", "/v1/nodes", reader, nil); strings.Contains(string(r.body), "192.168.10.2") || strings.Contains(string(r.body), `"direct"`) {
		t.Fatalf("nodes:read sees direct endpoints: %s", r.body)
	}
	if r := e.do("GET", "/v1/nodes", adminKey, nil); !strings.Contains(string(r.body), "https://192.168.10.2:9443") {
		t.Fatalf("admin does not see direct endpoints: %s", r.body)
	}

	// Offline nodes drop out.
	stop()
	waitFor(t, "phone gone", func() bool {
		_, ans := e.route(key, body)
		return !strings.Contains(strings.Join(directNodes(ans), ","), "phone")
	})
}

// direct.allowCrossSite: a subnet match from another public IP is offered; a site-only match needs the site.
func TestRouteAllowCrossSite(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.Direct.AllowCrossSite = true })
	e.directNode("phone", "", fakenode.Options{Direct: &protocol.Direct{Endpoints: []string{"https://192.168.10.2:9443", "https://10.9.0.2:9443"},
		CertSha256: certA, Subnets: []string{"192.168.10.0/24", "10.9.0.0/24"}}})
	key := e.key("app", "client", []string{"*"}, 0)
	_, ans := e.route(key, `{"model":"stub-embed","client":{"addrs":["192.168.10.78"]}}`, "X-Forwarded-For", "198.51.100.23")
	if got := strings.Join(directNodes(ans), ","); got != "phone|subnet|https://192.168.10.2:9443" {
		t.Fatalf("cross-site subnet match: %s", got)
	}
	_, ans = e.route(key, `{"model":"stub-embed","client":{"addrs":["172.16.0.4"]}}`, "X-Forwarded-For", "198.51.100.23")
	if len(directNodes(ans)) != 0 {
		t.Fatalf("no match offered: %v", directNodes(ans))
	}
}

func TestDirectUsageIngest(t *testing.T) {
	e := newEnv(t, nil)
	out := make(chan any, 4)
	e.directNode("phone", "", fakenode.Options{Outbox: out, Direct: &protocol.Direct{Endpoints: []string{"https://192.168.10.2:9443"}, CertSha256: certA,
		Subnets: []string{"192.168.10.0/24"}}})
	e.directNode("tv", "", fakenode.Options{Direct: &protocol.Direct{Endpoints: []string{"https://192.168.10.3:9443"}, CertSha256: certA,
		Subnets: []string{"192.168.10.0/24"}}})
	key := e.key("app", "client", []string{"*"}, 0)
	_, ans := e.route(key, `{"model":"stub-embed","client":{"addrs":["192.168.10.78"]}}`)
	var phoneJti, tvJti string
	for _, c := range ans.Candidates {
		if c.Type != "direct" {
			continue
		}
		p, _, _, err := ticket.Parse(c.Ticket)
		if err != nil {
			t.Fatal(err)
		}
		if c.Node == "phone" {
			phoneJti = p.Jti
		} else {
			tvJti = p.Jti
		}
	}
	if phoneJti == "" || tvJti == "" {
		t.Fatalf("tickets: %+v", ans.Candidates)
	}
	at := time.Now().Add(-2 * time.Second).Unix()
	out <- protocol.DirectUsage{Type: protocol.TypeDirectUse, Items: []protocol.DirectUsageItem{
		{Jti: phoneJti, Sub: "1", Model: "stub-embed", Status: 200, MS: 41, Bytes: 1234, At: json.RawMessage(itoa64(at)), IP: "192.168.10.78"},
		{Jti: phoneJti, Model: "stub-embed", Status: 200, MS: 41, Bytes: 1234},  // duplicate
		{Jti: tvJti, Model: "stub-embed", Status: 200, MS: 5},                   // issued to another node
		{Jti: strings.Repeat("0", 32), Model: "stub-embed", Status: 200, MS: 5}, // never issued
		{Jti: "not-a-jti", Model: "stub-embed", Status: 200},                    // malformed
	}}
	waitFor(t, "direct audit entry", func() bool {
		e.st.Flush()
		en, _, _ := e.st.AuditPage(10, 0, "app", "")
		for _, x := range en {
			if x.Source == store.SourceDirect {
				return true
			}
		}
		return false
	})
	// A resent batch after a reconnect is ignored.
	out <- protocol.DirectUsage{Type: protocol.TypeDirectUse, Items: []protocol.DirectUsageItem{{Jti: phoneJti, Model: "stub-embed", Status: 500, MS: 1}}}
	time.Sleep(100 * time.Millisecond)
	e.st.Flush()
	en, _, _ := e.st.AuditPage(10, 0, "app", "")
	var direct, tickets int
	for _, x := range en {
		switch x.Source {
		case store.SourceDirect:
			direct++
			if x.Node != "phone" || x.Status != 200 || x.MS != 41 || x.BytesIn != 1234 || x.RequestID != phoneJti || x.IP != "192.168.10.78" ||
				x.Endpoint != "/v1/models/stub-embed/run" || x.Time.Unix() != at {
				t.Fatalf("direct entry %+v", x)
			}
		case store.SourceTicket:
			tickets++
		}
	}
	if direct != 1 || tickets != 1 {
		t.Fatalf("audit: %d direct, %d ticket entries: %+v", direct, tickets, en)
	}
	u, _ := e.st.UsageSince(store.Day(time.Now().Add(-24 * time.Hour)))
	var got store.Usage
	for _, x := range u {
		if x.Key == "app" && x.Model == "stub-embed" {
			got = x
		}
	}
	if got.Requests != 2 || got.Tickets != 2 || got.Direct != 1 || got.DirectBytesIn != 1234 || got.DirectAvgMS != 41 || got.DirectErrors != 0 {
		t.Fatalf("usage %+v", got)
	}
	// Quota counts each ticket (two nodes → two requests), not the reported usage.
	if n, _ := e.st.RequestsOnDay("app", store.Day(time.Now())); n != 2 {
		t.Fatalf("requests on day %d", n)
	}
	m := string(e.do("GET", "/metrics", adminKey, nil).body)
	for _, want := range []string{`aigateway_direct_requests_total{node="phone",model="stub-embed",status="200"} 1`,
		`aigateway_tickets_issued_total{model="stub-embed"} 2`} {
		if !strings.Contains(m, want) {
			t.Fatalf("metrics lack %s", want)
		}
	}
	// The dashboard splits relay and direct.
	b := login(t, e)
	_, page, _ := b.get("/admin/usage")
	if !strings.Contains(page, "Direct") || !strings.Contains(page, "Tickets") {
		t.Fatalf("usage page lacks the direct split: %s", page)
	}
	if _, page, _ := b.get("/admin/nodes"); !strings.Contains(page, "https://192.168.10.2:9443") || !strings.Contains(page, certA) {
		t.Fatalf("nodes page lacks direct endpoints")
	}
}

func itoa64(n int64) string { return strconv.FormatInt(n, 10) }

func TestTicketQuotaAndRateLimit(t *testing.T) {
	e := newEnv(t, nil)
	out := make(chan any, 4)
	for _, n := range []string{"phone", "tv"} {
		ip := map[string]string{"phone": "192.168.10.2", "tv": "192.168.10.3"}[n]
		o := fakenode.Options{Direct: &protocol.Direct{Endpoints: []string{"https://" + ip + ":9443"}, CertSha256: certA,
			Subnets: []string{"192.168.10.0/24"}}}
		if n == "phone" {
			o.Outbox = out
		}
		e.directNode(n, "", o)
	}
	_, secret, err := e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: "quota", Kind: "client", Scopes: []string{"*"}, DailyQuota: 3})
	if err != nil {
		t.Fatal(err)
	}
	body := `{"model":"stub-embed","client":{"addrs":["192.168.10.78"]}}`
	// The route call is one request; the two tickets share what is left (2) and each gets 1 use, reserved now.
	r, a := e.route(secret, body)
	if r.status != 200 || len(directNodes(a)) != 2 || a.Candidates[0].Uses != 0 || a.Reusable {
		t.Fatalf("route: %d %s", r.status, r.body)
	}
	var phone ticket.Payload
	for _, c := range a.Candidates {
		if c.Node == "phone" {
			phone, _, _, _ = ticket.Parse(c.Ticket)
		}
	}
	// The reserved uses count already: the next call is refused although nothing was used yet.
	if r, _ := e.route(secret, body); r.status != 429 || errCode(t, r) != "quota_exceeded" {
		t.Fatalf("reserved uses not counted: %d %s", r.status, r.body)
	}
	// The node reports its use (and a duplicate, and a use beyond the ticket's): one more request.
	out <- protocol.DirectUsage{Type: protocol.TypeDirectUse, Items: []protocol.DirectUsageItem{
		{Jti: phone.Jti, Seq: 1, Model: "stub-embed", Status: 200, MS: 4}, {Jti: phone.Jti, Seq: 1, Model: "stub-embed", Status: 200, MS: 4},
		{Jti: phone.Jti, Seq: 2, Model: "stub-embed", Status: 200, MS: 4}}}
	waitFor(t, "use counted", func() bool {
		e.st.Flush()
		n, _ := e.st.RequestsOnDay("quota", store.Day(time.Now()))
		return n == 3 // the route call, the refused one (audited) and the use
	})
	time.Sleep(50 * time.Millisecond)
	e.st.Flush()
	if n, _ := e.st.RequestsOnDay("quota", store.Day(time.Now())); n != 3 {
		t.Fatalf("requests on day %d", n)
	}
	if r, _ := e.route(secret, body); r.status != 429 || errCode(t, r) != "quota_exceeded" {
		t.Fatalf("over quota: %d %s", r.status, r.body)
	}
	// Once the unused ticket expires its reservation is released: step the auth clock 2 min. Tickets, usage and
	// the store use the wall clock end to end, so the step cannot be made on a fixed clock; it must not cross a
	// UTC quota day (that resets the quota), so the rest of the test is skipped in the 2 minutes before midnight.
	later := time.Now().Add(2 * time.Minute)
	if store.Day(later) != store.Day(time.Now()) {
		t.Skip("within 2 minutes of midnight UTC: stepping the auth clock would cross the quota day")
	}
	e.srv.Auth().SetClock(func() time.Time { return later })
	if h := e.srv.Auth().Headroom(e.srv.Auth().Authenticate(secret), 10); h != 1 {
		t.Fatalf("headroom after expiry %d", h)
	}
	e.srv.Auth().SetClock(time.Now)
	// Rate limit 3/min: the first call reserves one use per ticket, so the second is refused at once.
	rl := e.key("slow", "client", []string{"*"}, 3)
	if r, a := e.route(rl, body); r.status != 200 || len(directNodes(a)) != 2 || a.Candidates[0].Uses != 0 {
		t.Fatalf("first: %d %s", r.status, r.body)
	} else if p, _, _, _ := ticket.Parse(a.Candidates[0].Ticket); p.Uses != 0 {
		t.Fatalf("single use ticket carries uses %d", p.Uses)
	}
	if r, _ := e.route(rl, body); r.status != 429 || errCode(t, r) != "rate_limited" {
		t.Fatalf("rate limit: %d %s", r.status, r.body)
	}
	// Rate 2/min: one use left for two tickets → none, relay only.
	two := e.key("two", "client", []string{"*"}, 2)
	if r, a := e.route(two, body); r.status != 200 || len(directNodes(a)) != 0 {
		t.Fatalf("no headroom: %d %v", r.status, directNodes(a))
	}
	// Concurrent route calls never hand out more uses than the quota: calls + issued uses ≤ 21.
	_, conc, _ := e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: "conc", Kind: "client", Scopes: []string{"*"}, DailyQuota: 21})
	var wg sync.WaitGroup
	var mu sync.Mutex
	total := 0
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, a := e.route(conc, body)
			mu.Lock()
			defer mu.Unlock()
			if r.status == 200 {
				total++ // the call
				for _, c := range a.Candidates {
					if c.Type == "direct" {
						total += max(c.Uses, 1)
					}
				}
			}
		}()
	}
	wg.Wait()
	if total > 21 || total == 0 {
		t.Fatalf("calls + uses %d", total)
	}
	// direct.ticketUses bounds the uses.
	e2 := newEnv(t, func(c *config.Config) { c.Direct.TicketUses = 5 })
	e2.directNode("phone", "", fakenode.Options{Direct: &protocol.Direct{Endpoints: []string{"https://192.168.10.2:9443"}, CertSha256: certA,
		Subnets: []string{"192.168.10.0/24"}}})
	if _, a := e2.route(e2.key("app", "client", []string{"*"}, 0), body); len(a.Candidates) != 2 || a.Candidates[0].Uses != 5 {
		t.Fatalf("ticketUses 5: %+v", a.Candidates)
	}
}

func TestTicketKeysWelcomeAndRotation(t *testing.T) {
	e := newEnv(t, nil)
	welcomed := make(chan protocol.Welcome, 1)
	frames := make(chan protocol.Tickets, 1)
	e.directNode("phone", "", fakenode.Options{
		Direct:    &protocol.Direct{Endpoints: []string{"https://192.168.10.2:9443"}, CertSha256: certA, Subnets: []string{"192.168.10.0/24"}},
		OnWelcome: func(w protocol.Welcome) { welcomed <- w },
		OnFrame: func(typ string, data []byte) {
			var tk protocol.Tickets
			if typ == protocol.TypeTickets && json.Unmarshal(data, &tk) == nil {
				frames <- tk
			}
		}})
	w := <-welcomed
	if w.Tickets == nil || len(w.TicketKeys) != 1 || w.TicketKeys[0] != *w.Tickets {
		t.Fatalf("welcome tickets: %+v", w)
	}
	pub, _ := base64.StdEncoding.DecodeString(w.Tickets.PublicKey)
	if ticket.KeyID(pub) != w.Tickets.KeyID {
		t.Fatalf("keyId %s does not match the key", w.Tickets.KeyID)
	}
	r := e.do("POST", "/v1/admin/tickets/rotate", adminKey, nil)
	if r.status != 200 {
		t.Fatalf("rotate: %d %s", r.status, r.body)
	}
	var tk protocol.Tickets
	select {
	case tk = <-frames:
	case <-time.After(5 * time.Second):
		t.Fatal("no tickets frame after rotation")
	}
	if tk.Tickets == nil || tk.Tickets.KeyID == w.Tickets.KeyID || len(tk.TicketKeys) != 2 || tk.TicketKeys[1].KeyID != w.Tickets.KeyID {
		t.Fatalf("tickets frame %+v", tk)
	}
	key := e.key("app", "client", []string{"*"}, 0)
	_, ans := e.route(key, `{"model":"stub-embed","client":{"addrs":["192.168.10.78"]}}`)
	p, _, _, err := ticket.Parse(ans.Candidates[0].Ticket)
	if err != nil || p.Kid != tk.Tickets.KeyID {
		t.Fatalf("new tickets not signed with the new key: %v %s", err, p.Kid)
	}
	// The key survives a restart of the hub (it is in the database).
	keys, _ := e.st.TicketKeys(time.Now().Add(-time.Hour))
	if len(keys) != 2 || keys[0].KeyID != tk.Tickets.KeyID || keys[1].RetiredAt == nil {
		t.Fatalf("stored keys %+v", keys)
	}
}

func TestDirectDisabled(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.Direct.Enabled = false })
	welcomed := make(chan protocol.Welcome, 1)
	e.directNode("phone", "", fakenode.Options{OnWelcome: func(w protocol.Welcome) { welcomed <- w },
		Direct: &protocol.Direct{Endpoints: []string{"https://192.168.10.2:9443"}, CertSha256: certA, Subnets: []string{"192.168.10.0/24"}}})
	if w := <-welcomed; w.Tickets != nil || len(w.TicketKeys) != 0 {
		t.Fatalf("welcome carries ticket keys with direct off: %+v", w)
	}
	_, ans := e.route(e.key("app", "client", []string{"*"}, 0), `{"model":"stub-embed","client":{"addrs":["192.168.10.78"]}}`)
	if len(ans.Candidates) != 1 || ans.Candidates[0].Type != "relay" || ans.DirectUnavailable != "disabled" {
		t.Fatalf("candidates with direct off: %+v", ans)
	}
}

// The demo: a buyer's client (default rate limit, a priced market listing) makes 30 direct calls, dropping its
// ticket early and asking /v1/route again (as the demo client did after use 1 and use 20). Before, the first
// ticket took all the headroom (100 of 119), so the second got 18 and the third none: "no node near this device"
// although the TV was near, and a 60 s skip. Now a route call reserves at most half of the headroom, so every
// call gets a ticket; when the headroom really is used up the answer says so ("quota_reserved") with a retry hint.
func TestRouteSteadyClientKeepsDirectTickets(t *testing.T) {
	e := newMarketEnv(t, nil)
	bob := e.owner("customer-demo")
	out := make(chan any, 16)
	e.directNode("living-room-tv", "", fakenode.Options{Outbox: out, Direct: &protocol.Direct{Endpoints: []string{"https://192.168.10.3:9443"},
		CertSha256: certA, Subnets: []string{"192.168.10.0/24"}}})
	e.list("living-room-tv", "stub-embed", 150, store.VisibilityMarket) // 0.00015 per use
	_ = e.st.Grant(bob, 10_000_000, "demo-1", "")
	key := e.ownerKey("customer-app", "client", bob) // default 120 requests/min
	body := `{"model":"stub-embed","client":{"addrs":["192.168.10.78"]}}`
	hash := ticket.BodySha256([]byte("jpeg"))
	direct, reported := 0, 0
	for round, n := range []int{1, 19, 5, 5} { // uses per ticket before the client drops it
		r, a := e.route(key, body)
		if r.status != 200 || len(directNodes(a)) != 1 || a.DirectUnavailable != "" {
			t.Fatalf("round %d (after %d direct calls): %d %s", round, direct, r.status, r.body)
		}
		c := a.Candidates[0]
		p, _, _, _ := ticket.Parse(c.Ticket)
		rk, _ := base64.StdEncoding.DecodeString(c.ReceiptKey)
		if c.Uses < n {
			t.Fatalf("round %d: ticket good for %d, need %d", round, c.Uses, n)
		}
		var items []protocol.DirectUsageItem
		for seq := 1; seq <= n; seq++ {
			items = append(items, protocol.DirectUsageItem{Jti: p.Jti, Seq: seq, Model: "stub-embed", Status: 200, MS: 30,
				Receipt: ticket.Receipt(rk, p.Jti, seq, hash), BodySha256: hash})
		}
		out <- protocol.DirectUsage{Type: protocol.TypeDirectUse, Items: items}
		direct += n
		reported += n
		waitFor(t, fmt.Sprintf("round %d: %d uses reported", round, n), func() bool {
			h, _ := e.st.HoldByRef("t:" + p.Jti)
			return h.Consumed == n
		})
	}
	if direct != 30 {
		t.Fatalf("direct calls %d", direct)
	}
	e.ledgerOK()

	// A key whose headroom is taken by reserved uses: no direct ticket, and the answer says why and for how long.
	tight := e.key("tight", "client", []string{"*"}, 3)
	if _, a := e.route(tight, body); len(directNodes(a)) != 1 || a.Candidates[0].Uses > 1 { // 3 − 1 call = 2, half → 1 use
		t.Fatalf("tight first: %+v", a)
	}
	_, a := e.route(tight, body) // 3 − 2 calls − 1 reserved = 0
	if len(directNodes(a)) != 0 || a.DirectUnavailable != "quota_reserved" || a.DirectRetryAfter < 1 || a.DirectRetryAfter > 90 {
		t.Fatalf("tight second: %+v", a)
	}
	// A buyer whose available balance cannot cover one use of the ticket: "insufficient_credits" (the relay still
	// works: the call itself is not refused while one use is affordable on the relay).
	poor := e.owner("poor")
	_ = e.st.Grant(poor, 150, "p", "")
	pk := e.ownerKey("poor-app", "client", poor)
	e.directNode("tv2", "", fakenode.Options{Direct: &protocol.Direct{Endpoints: []string{"https://192.168.10.4:9443"}, CertSha256: certA,
		Subnets: []string{"192.168.10.0/24"}}})
	e.list("tv2", "stub-embed", 150, store.VisibilityMarket)
	r, a := e.route(pk, body) // two priced near nodes share 0.00015: neither ticket is covered
	if r.status != 200 || len(directNodes(a)) != 0 || a.DirectUnavailable != "insufficient_credits" {
		t.Fatalf("poor: %d %s", r.status, r.body)
	}
}

// Same site: the same public address (NAT), or for IPv6 the same /64 (no NAT: every device has its own address).
func TestSameSite(t *testing.T) {
	a := netip.MustParseAddr
	for _, c := range []struct {
		node, client string
		exact, link  bool
	}{
		{"203.0.113.7", "203.0.113.7", true, false},
		{"203.0.113.7", "203.0.113.8", false, false},
		{"2001:db8:1:2:aaaa::1", "2001:db8:1:2:bbbb:cccc:dddd:eeee", false, true}, // same /64: a hint, not proof
		{"2001:db8:1:2::1", "2001:db8:1:3::1", false, false},                      // another /64
		{"2001:db8:1:2::1", "203.0.113.7", false, false},                          // families differ: unknown
		{"::ffff:203.0.113.7", "::ffff:203.0.113.8", false, false},
	} {
		if e, l := sameSite(a(c.node), a(c.client)); e != c.exact || l != c.link {
			t.Fatalf("sameSite(%s, %s) = %v, %v", c.node, c.client, e, l)
		}
	}
	if e, l := sameSite(netip.Addr{}, a("203.0.113.7")); e || l {
		t.Fatal("unknown node address matched")
	}
	dn := nodes.DirectNode{Name: "tv", RemoteIP: "2001:db8:1:2:aaaa::1", Direct: protocol.Direct{Endpoints: []string{"https://192.168.10.3:9443"}},
		Subnets: []netip.Prefix{netip.MustParsePrefix("192.168.10.0/24")}, Hosts: []netip.Addr{a("192.168.10.3")}}
	// A shared /64 alone (e.g. a hosting or hotel network) must not reveal the node's LAN endpoints.
	if m, _ := directMatch(dn, nil, a("2001:db8:1:2:1234::9"), false); m != "" {
		t.Fatalf("/64 alone matched: %q", m)
	}
	if m, _ := directMatch(dn, []netip.Addr{a("10.0.0.5")}, a("2001:db8:1:2:1234::9"), false); m != "" {
		t.Fatalf("/64 with an address outside the node's subnets matched: %q", m)
	}
	// Same /64 plus a client address inside the node's advertised subnet: a subnet match.
	if m, near := directMatch(dn, []netip.Addr{a("192.168.10.9")}, a("2001:db8:1:2:1234::9"), false); m != matchSubnet || !near[0] {
		t.Fatalf("ipv6 link + subnet: %q %v", m, near)
	}
	if m, _ := directMatch(dn, []netip.Addr{a("192.168.10.9")}, a("2001:db8:9:2::9"), false); m != "" {
		t.Fatalf("other site matched: %q", m)
	}
}
