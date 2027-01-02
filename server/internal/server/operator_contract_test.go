// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/store"
)

// The operator API v1 (docs/OPERATOR-API.md): docs/schema/operator-api-v1.json, an OpenAPI 3.1 document, against a
// running hub. What the hub sends and the document does not name is an error, and so is what the document names and
// the hub does not send.

type object = map[string]any

type operatorContract struct {
	t    *testing.T
	doc  object
	e    *env
	keys map[string]string // scope → operator key
	seen map[string]bool   // operations, query parameters and fields that were used (a parameter: uses)
}

func readOperatorContract(t *testing.T) *operatorContract {
	t.Helper()
	b, err := os.ReadFile("../../../docs/schema/operator-api-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	c := &operatorContract{t: t, keys: map[string]string{}, seen: map[string]bool{}}
	if err := json.Unmarshal(b, &c.doc); err != nil {
		t.Fatal(err)
	}
	return c
}

// at follows the keys of nested objects; nil when one is absent.
func at(v any, keys ...string) any {
	for _, k := range keys {
		m, _ := v.(object)
		v = m[k]
	}
	return v
}

func (c *operatorContract) operations() map[string]object {
	out := map[string]object{}
	for path, methods := range c.doc["paths"].(object) {
		for m, op := range methods.(object) {
			out[strings.ToUpper(m)+" "+path] = op.(object)
		}
	}
	return out
}

// operatorScope is the scope of an operator key that may make the request ("" when only the admin key may), and
// whether the request needs a key at all.
func operatorScope(op object) (scope string, key bool) {
	for _, s := range op["security"].([]any) {
		key = true
		if l, ok := s.(object)["operatorKey"].([]any); ok {
			scope = l[0].(string)
		}
	}
	return scope, key
}

// field is one declared field: its schema, its name in seen, and whether it is always there.
type field struct {
	schema   object
	name     string
	required bool
}

// fields are the declared fields of an object schema called name, those of allOf included.
func (c *operatorContract) fields(name string, s object) map[string]field {
	out := map[string]field{}
	if r, ok := s["$ref"].(string); ok {
		name = strings.TrimPrefix(r, "#/components/schemas/")
		s, ok = at(c.doc, "components", "schemas", name).(object)
		if !ok {
			c.t.Fatalf("no schema %s", r)
		}
	}
	parts, _ := s["allOf"].([]any)
	for _, p := range parts {
		for k, f := range c.fields(name, p.(object)) {
			out[k] = f
		}
	}
	props, _ := s["properties"].(object)
	for k, p := range props {
		out[k] = field{p.(object), name + "." + k, false}
	}
	required, _ := s["required"].([]any)
	for _, k := range required {
		f := out[k.(string)]
		f.required = true
		out[k.(string)] = f
	}
	return out
}

// check reports where v is not what schema s, called name, says.
func (c *operatorContract) check(where, name string, s object, v any) {
	c.t.Helper()
	full := s
	if r, ok := s["$ref"].(string); ok {
		if !strings.HasPrefix(r, "#") { // a schema of its own, with its own test
			return
		}
		name = strings.TrimPrefix(r, "#/components/schemas/")
		full, _ = at(c.doc, "components", "schemas", name).(object)
	}
	if v == nil {
		if types, _ := full["type"].([]any); !slices.Contains(types, any("null")) {
			c.t.Errorf("%s is null", where)
		}
		return
	}
	typ := ""
	switch x := v.(type) {
	case bool:
		typ = "boolean"
	case string:
		typ = "string"
		if p, ok := full["pattern"].(string); ok && !regexp.MustCompile(p).MatchString(x) {
			c.t.Errorf("%s: %q does not match %s", where, x, p)
		}
		if enum, ok := full["enum"].([]any); ok && !slices.Contains(enum, v) {
			c.t.Errorf("%s: %q is none of %v", where, x, enum)
		}
		if _, err := time.Parse(time.RFC3339, x); err != nil && full["format"] == "date-time" {
			c.t.Errorf("%s: %q is no time", where, x)
		}
	case float64:
		typ = "number"
		if x == float64(int64(x)) {
			typ = "integer"
		}
	case []any:
		typ = "array"
		items, _ := full["items"].(object)
		for i, y := range x {
			c.check(fmt.Sprintf("%s[%d]", where, i), name, items, y)
		}
	case object:
		typ = "object"
		more, isMap := full["additionalProperties"].(object)
		fields := c.fields(name, s)
		for k, y := range x {
			f, ok := fields[k]
			switch {
			case ok:
				c.seen[f.name] = true
				c.check(where+"."+k, f.name, f.schema, y)
			case isMap:
				c.check(where+"."+k, name, more, y)
			case len(fields) > 0 && full["x-more"] != true:
				c.t.Errorf("%s.%s is not in the contract", where, k)
			}
		}
		for k, f := range fields {
			if _, ok := x[k]; f.required && !ok {
				c.t.Errorf("%s.%s is missing", where, k)
			}
		}
	}
	types, ok := full["type"].([]any)
	if !ok {
		types = []any{full["type"]}
	}
	ok = slices.Contains(types, any(typ)) || typ == "integer" && slices.Contains(types, any("number"))
	if full["allOf"] == nil && !ok {
		c.t.Errorf("%s: %s, want %v", where, typ, full["type"])
	}
}

// call makes one request of the contract, with an operator key where a scope allows it, and returns the answer after
// comparing both with the contract. target is the path with its id and query.
func (c *operatorContract) call(method, target, body string) object {
	c.t.Helper()
	path, query, _ := strings.Cut(target, "?")
	var id, name string
	var op object
	for n, o := range c.operations() { // the path without {id} wins: /accounts/invites is no account
		m, p, _ := strings.Cut(n, " ")
		re := regexp.MustCompile("^" + strings.Replace(regexp.QuoteMeta(p), `\{id\}`, "([0-9]+)", 1) + "$")
		if sub := re.FindStringSubmatch(path); m == method && sub != nil {
			name, op, id = n, o, strings.Join(sub[1:], "")
		}
	}
	if op == nil {
		c.t.Fatalf("%s %s is not in the contract", method, path)
	}
	first := !c.seen[name]
	c.seen[name] = true
	declared := map[string]bool{}
	params, _ := op["parameters"].([]any)
	for _, p := range params {
		declared[p.(object)["name"].(string)] = true
	}
	if declared["id"] != (id != "") {
		c.t.Errorf("%s: the parameter id", name)
	}
	q, _ := url.ParseQuery(query)
	for k := range q {
		if !declared[k] {
			c.t.Errorf("%s: the parameter %s is not in the contract", name, k)
		}
	}
	if s, ok := at(op, "requestBody", "content", "application/json", "schema").(object); ok {
		var v any
		if err := json.Unmarshal([]byte(body), &v); err != nil {
			c.t.Fatalf("%s: %v", name, err)
		}
		c.check(name+" body", name+" body", s, v)
		if first {
			c.refused(method, target, `{"unknownField":1,`+strings.TrimPrefix(body, "{"), 400)
		}
	} else if body != "" {
		c.t.Errorf("%s takes no body", name)
	}
	key := ""
	if scope, needs := operatorScope(op); scope != "" {
		key = c.keys[scope]
	} else if needs {
		key = adminKey
	}
	var raw []byte
	if body != "" {
		raw = []byte(body)
	}
	r := c.e.do(method, target, key, raw, "Host", "hub.test") // the account pages answer under their own name only
	for status, res := range op["responses"].(object) {
		if status == "default" {
			continue
		}
		if strconv.Itoa(r.status) != status {
			c.t.Fatalf("%s: %d %s, want %s", name, r.status, r.body, status)
		}
		ct := r.header.Get("Content-Type")
		content, _ := at(res, "content", ct).(object)
		if content == nil {
			c.t.Fatalf("%s: answers %s", name, ct)
		}
		if ct != "application/json" {
			return nil
		}
		var v any
		if err := json.Unmarshal(r.body, &v); err != nil {
			c.t.Fatalf("%s: %v", name, err)
		}
		c.check(name, name, content["schema"].(object), v)
		out, _ := v.(object)
		return out
	}
	return nil
}

// uses marks a query parameter as used, when it had its effect: the hub ignores a name it does not know without a word.
func (c *operatorContract) uses(operation, param string, effect bool) {
	c.t.Helper()
	c.seen[operation+"?"+param] = true
	if !effect {
		c.t.Errorf("%s: %s does nothing", operation, param)
	}
}

// narrows lists path with and without one query parameter. With it every item must be one to keep, without it not every
// item; for limit=1, keep is nil.
func (c *operatorContract) narrows(path, list, query string, keep func(object) bool) {
	c.t.Helper()
	all, _ := c.call("GET", path, "")[list].([]any)
	some, _ := c.call("GET", path+"?"+query, "")[list].([]any)
	param, _, _ := strings.Cut(query, "=")
	drop := func(x any) bool { return !keep(x.(object)) }
	if keep == nil {
		c.uses("GET "+path, param, len(all) > 1 && len(some) == 1)
		return
	}
	c.uses("GET "+path, param, slices.ContainsFunc(all, drop) && len(some) > 0 && !slices.ContainsFunc(some, drop))
}

// refused makes a request with the admin key that the hub must refuse with status, in the contract's words for it.
func (c *operatorContract) refused(method, path, body string, status int) {
	c.t.Helper()
	r := c.e.do(method, path, adminKey, []byte(body))
	var v any
	if err := json.Unmarshal(r.body, &v); err != nil || r.status != status {
		c.t.Errorf("%s %s: %d %s, want %d", method, path, r.status, r.body, status)
		return
	}
	c.check("a refusal", "Error", at(c.doc, "components", "responses", "Error", "content", "application/json", "schema").(object), v)
}

// unused are the declared fields that never came, below the schema s called name.
func (c *operatorContract) unused(name string, s any, out map[string]bool) {
	switch x := s.(type) {
	case object:
		if props, ok := x["properties"].(object); ok {
			for k, p := range props {
				if !c.seen[name+"."+k] {
					out[name+"."+k] = true
				}
				c.unused(name+"."+k, p, out)
			}
		}
		c.unused(name, x["items"], out)
		c.unused(name, x["allOf"], out)
	case []any:
		for _, y := range x {
			c.unused(name, y, out)
		}
	}
}

func whole(v any) int64 { n, _ := v.(float64); return int64(n) }

func TestOperatorContract(t *testing.T) {
	c := readOperatorContract(t)
	vector := c.doc["x-webhook-vector"].(object)
	secret, err := config.WebhookKey(vector["secret"].(string))
	if err != nil {
		t.Fatal(err)
	}
	type delivered struct {
		header http.Header
		body   []byte
	}
	var mu sync.Mutex
	var got []delivered
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, delivered{r.Header, b})
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer hook.Close()
	e := creditsEnv(t, func(cfg *config.Config) {
		cfg.PublicBase = testOrigin
		cfg.Events.Webhook = config.EventsWebhook{URL: hook.URL, Secret: secret, AllowPrivate: true}
		cfg.OperatorKeys = nil
		for s := range auth.OperatorScopes {
			c.keys[s] = fmt.Sprintf("%-40s", s)
			c.keys[s] = strings.ReplaceAll(c.keys[s], " ", "-")
			cfg.OperatorKeys = append(cfg.OperatorKeys, config.OperatorKey{Name: strings.ReplaceAll(s, ":", "-"), Key: c.keys[s], Scopes: []string{s}})
		}
	})
	c.e = e
	const accounts, ledger = "/v1/admin/accounts", "/v1/admin/credits"
	id := func(n int64) string { return "/" + strconv.FormatInt(n, 10) }

	c.call("GET", "/healthz", "")
	c.call("GET", "/readyz", "")
	c.call("PUT", ledger+"/prices", `{"version":"p1","effectiveAt":"2026-01-01T00:00:00Z","sizeMultipliers":{"S":1,"M":2,"L":4},"maxPrice":1,
		"welcomeGrant":20,"models":{"stub-embed":0.1}}`)
	c.call("GET", ledger+"/prices", "")

	// An invite, an account, its limits.
	c.call("PUT", accounts+"/policy", `{"registration":"invite","maxAccounts":20}`)
	c.call("GET", accounts+"/policy", "")
	first := c.call("POST", accounts+"/invites", `{"note":"for nobody"}`)
	c.call("DELETE", accounts+"/invites"+id(whole(at(first, "invite", "id"))), "")
	inv := c.call("POST", accounts+"/invites", `{"note":"for alice","days":2,"handle":"alice"}`)
	invite := whole(at(inv, "invite", "id"))
	if invite <= whole(at(first, "invite", "id")) {
		t.Errorf("an invite id was used again: %d", invite)
	}
	if n := len(c.call("GET", accounts+"/invites", "")["invites"].([]any)); n != 2 {
		t.Errorf("%d invites, want the revoked one too", n)
	}
	code := inv["code"].(string)
	if inv["link"] != testOrigin+"/account/register?invite="+code {
		t.Errorf("invite link %v", inv["link"])
	}
	shows := func(path, handle string) bool {
		return strings.Contains(string(e.do("GET", path, "", nil, "Host", "hub.test").body), handle)
	}
	c.call("GET", "/account/register?invite="+code, "")
	c.uses("GET /account/register", "invite", shows("/account/register?invite="+code, "alice") && !shows("/account/register", "alice"))
	e.acctBrowser().register(newAuthenticator(), "alice", code)
	page := c.call("GET", accounts, "")
	alice := page["accounts"].([]any)[0].(object)
	owner := whole(alice["owner"])
	c.call("PUT", accounts+id(owner)+"/limits", `{"maxKeys":3,"maxNodes":2,"ratePerMin":120,"dailyQuota":2000,"monthlyBytes":5000000,"maxInFlight":4}`)

	// 0 is none for keys and devices and no cap for the rest; a key made on the account page has no numbers of its own.
	bob := e.acctBrowser()
	bob.register(newAuthenticator(), "bob", c.call("POST", accounts+"/invites", `{"note":"for bob"}`)["code"].(string))
	c.narrows(accounts, "accounts", "limit=1", nil)
	c.narrows(accounts, "accounts", "offset=1", func(x object) bool { return whole(x["owner"]) != owner })
	bobs := whole(c.call("GET", accounts+"?offset=1", "")["accounts"].([]any)[0].(object)["owner"])
	tok := bob.csrf("/account")
	c.call("PUT", accounts+id(bobs)+"/limits", `{"maxKeys":2,"maxNodes":1,"ratePerMin":0,"dailyQuota":7}`)
	bob.form("/account/keys", tok, url.Values{"name": {"one"}})
	c.call("PUT", accounts+id(bobs)+"/limits", `{"maxKeys":0,"maxNodes":0,"ratePerMin":0,"dailyQuota":0}`)
	if res, _ := bob.form("/account/keys", tok, url.Values{"name": {"two"}}); res.StatusCode != 400 {
		t.Errorf("a key with maxKeys 0: %d", res.StatusCode)
	}
	if res, _ := bob.form("/account/devices/pair", tok, url.Values{}); res.StatusCode != 409 {
		t.Errorf("a device with maxNodes 0: %d", res.StatusCode)
	}
	if ks, err := e.st.OwnerKeys(bobs, false); err != nil || len(ks) != 1 || ks[0].RatePerMin != 0 || ks[0].DailyQuota != 0 {
		t.Errorf("bob's key after the change: %+v %v", ks, err)
	}

	// A device, requests up to a quota, a day's usage.
	device := c.call("POST", "/v1/admin/owners"+id(owner)+"/keys", `{"name":"alice.shelf","kind":"node"}`)
	c.call("DELETE", "/v1/admin/keys"+id(whole(at(device, "key", "id"))), "")
	e.ownerNode(owner, "alice.tv", []string{"stub-embed"})
	app := c.call("POST", "/v1/admin/owners"+id(owner)+"/keys", `{"name":"alice.app","kind":"client","scopes":["*"],"ratePerMinute":30,"dailyQuota":1}`)
	for range 2 {
		e.do("POST", "/v1/models/stub-embed/run", app["secret"].(string), jpegBytes(t), "Content-Type", "image/jpeg")
	}
	e.st.Record(store.Entry{Time: time.Now().AddDate(0, 0, -4), Key: "alice.app", Owner: owner, Method: "POST", Endpoint: "/v1/x", Model: "stub-embed", Status: 200})
	e.st.Flush()
	yesterday := store.Day(time.Now().AddDate(0, 0, -1))
	ofAlice := func(x object) bool { return whole(x["owner"]) == owner }
	c.narrows("/v1/admin/usage", "usage", "by=owner", func(x object) bool { return x["key"] == nil })
	c.narrows("/v1/admin/usage", "usage", "days=2", func(x object) bool { return x["day"].(string) >= yesterday })
	c.narrows("/v1/admin/usage", "usage", "owner="+strconv.FormatInt(owner, 10), ofAlice)
	c.call("GET", accounts, "") // now with a last use
	e.srv.events.usageDaily(time.Now().Add(25 * time.Hour))

	// Credits: a sale, a release, corrections, freezes, a probe.
	robot := whole(at(c.call("POST", "/v1/admin/owners", `{"name":"robot"}`), "owner", "id"))
	tv, _, err := e.st.NodeKeyByName("alice.tv")
	if err != nil {
		t.Fatal(err)
	}
	body := func(s string) string {
		return strings.NewReplacer("ALICE", strconv.FormatInt(owner, 10), "ROBOT", strconv.FormatInt(robot, 10)).Replace(s)
	}
	c.call("POST", ledger+"/grants", body(`{"owner":ROBOT,"credits":"10.5","ref":"g1","tag":"gift","memo":"to start","actor":"billing"}`))
	if c.call("POST", ledger+"/grants", body(`{"owner":ROBOT,"credits":10.5,"ref":"g1","actor":"billing"}`))["duplicate"] != true {
		t.Error("the same grant counted twice")
	}
	sale := func(ref string) int64 {
		res := e.creditHold(ref, robot, owner, tv, credits.Unit, credits.EarnPolicy{Pending: time.Hour})
		for _, x := range res.Entries {
			if x.Kind == credits.KindEarn {
				return x.ID
			}
		}
		t.Fatalf("no earn entry in %+v", res)
		return 0
	}
	earn := sale("r:1")
	c.call("POST", ledger+"/reversals", fmt.Sprintf(`{"entry":%d,"reason":"a test","actor":"billing","ref":"v1"}`, earn))
	sale("r:2")
	reported := map[int64]string{} // the event of each one's report
	for o, reason := range map[int64]string{robot: "wrong", owner: "attack"} {
		es, err := e.st.CreditEntries(o, 0, 1)
		if err != nil || len(es) != 1 {
			t.Fatalf("the last entry of %d: %v %v", o, es, err)
		}
		if _, _, err := e.st.ReportUse(o, es[0].ID, reason, time.Now()); err != nil {
			t.Fatal(err)
		}
		reported[o] = store.DerivedEventID(credits.EventReported, strconv.FormatInt(es[0].ID, 10))
	}
	c.narrows(ledger+"/reports", "reports", "limit=1", nil)
	c.narrows(ledger+"/reports", "reports", "after=1", func(x object) bool { return whole(x["report"]) > 1 })
	if _, err := e.st.Reserve(store.HoldRequest{Ref: "r:3", Buyer: robot, KeyName: "app", Model: "stub-embed", Source: store.HoldRelay, Amount: credits.Unit,
		FeeBps: 1500, ExpiresAt: time.Now().Add(time.Hour), Seller: owner, NodeKey: tv, SizeClass: credits.SizeS, PriceVersion: "p1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.ReleaseHold("r:3", credits.ReleaseNotServed, time.Now()); err != nil {
		t.Fatal(err)
	}
	c.call("POST", ledger+"/adjustments", body(`{"owner":ROBOT,"credits":-1.25,"reason":"a test","actor":"billing","ref":"a1"}`))
	freeze := c.call("POST", ledger+"/freezes", body(`{"owner":ALICE,"node":"alice.tv","reason":"a look","actor":"billing","ref":"f1"}`))
	c.call("POST", ledger+"/freezes"+id(whole(at(freeze, "freeze", "id")))+"/lift", `{"actor":"billing"}`)
	c.call("POST", ledger+"/freezes", body(`{"owner":ROBOT,"reason":"a look","actor":"billing","ref":"f2"}`))
	if e.srv.sweepCredits(time.Now().Add(2*time.Hour)) == 0 {
		t.Error("no earning became available")
	}
	c.call("POST", ledger+"/canary", `{"node":"alice.tv","model":"stub-embed","ok":false,"latencyMs":12.5,"reason":"wrong answer","ref":"c1"}`)
	c.call("POST", ledger+"/canary", `{"node":"alice.tv","model":"stub-embed","ok":true,"latencyMs":9,"ref":"c2"}`)
	c.narrows(ledger+"/canary", "results", "limit=1", nil)
	c.narrows(ledger+"/freezes", "freezes", "limit=1", nil)
	c.narrows(ledger+"/freezes", "freezes", "active=1", func(x object) bool { return x["liftedAt"] == nil })
	c.call("GET", ledger, "")
	c.narrows(ledger+"/balances", "balances", "limit=1", nil)
	c.narrows(ledger+"/balances", "balances", "after=1", func(x object) bool { return whole(x["owner"]) > 1 })
	c.narrows(ledger+"/entries", "entries", "limit=1", nil)
	c.narrows(ledger+"/entries", "entries", "after=2", func(x object) bool { return whole(x["id"]) > 2 })
	c.narrows(ledger+"/entries", "entries", "owner="+strconv.FormatInt(owner, 10), ofAlice)

	// Off and on, away and back.
	c.call("POST", accounts+id(owner)+"/disable", "")
	c.call("POST", accounts+id(owner)+"/enable", "")
	short := c.call("GET", accounts+id(owner)+"/export?history=0", "")
	c.uses("GET "+accounts+"/{id}/export", "history", short["usage"] == nil && c.call("GET", accounts+id(owner)+"/export", "")["usage"] != nil)
	export := e.do("GET", accounts+id(owner)+"/export", adminKey, nil).body
	c.call("DELETE", accounts+id(owner), `{"confirm":"alice"}`)
	c.refused("POST", accounts+"/invites", `{"handle":"alice"}`, 409) // the handle of a deleted account stays taken
	c.refused("POST", accounts+"/invites", `{"handle":"hub"}`, 400)   // reserved
	c.refused("POST", accounts+"/invites", `{"handle":"a b"}`, 400)
	back := c.call("POST", "/v1/admin/import?keepLimits=1", strings.Replace(string(export), `"handle": "alice"`, `"handle": "alicia"`, 1))
	now := whole(at(back, "account", "owner"))
	if now == owner {
		t.Errorf("owner %d was used again", owner)
	}
	moved := c.call("GET", accounts+"?offset=1", "")["accounts"].([]any)[0]
	c.uses("POST /v1/admin/import", "keepLimits", whole(at(moved, "limits", "maxKeys")) == 3 && e.cfg.Accounts.Defaults.MaxKeys != 3)
	enrol := c.call("POST", accounts+id(now)+"/enrolment", "")
	link, _ := at(enrol, "enrolment", "link").(string)
	if !strings.HasPrefix(link, testOrigin+"/account/enrol?code=") {
		t.Errorf("enrolment link %q", link)
	}
	c.call("GET", strings.TrimPrefix(link, testOrigin), "")
	c.uses("GET /account/enrol", "code", shows(strings.TrimPrefix(link, testOrigin), "alicia") && !shows("/account/enrol", "alicia"))
	c.call("GET", "/account/signin", "")

	// The four events of provision requests need a group and a recipe (provision_test.go): here only their fields.
	for _, typ := range []string{store.EventProvisionRequested, store.EventProvisionClosed, store.EventProvisionOptin, store.EventProvisionWithdrawn} {
		e.srv.provisionEvent(now, typ, "", provisionData{Request: 1, Group: 2, Node: 3, Reason: "closed"})
	}

	// The feed, and the same events at the webhook.
	webhooks := c.doc["webhooks"].(object)
	waitFor(t, "every event delivered", func() bool {
		evs := outbox(t, e.st)
		return !slices.ContainsFunc(evs, func(x store.OutboxEvent) bool { return x.State() != store.EventDelivered })
	})
	feed, ids := c.call("GET", "/v1/admin/events?after=0&limit=1000", ""), map[string]bool{}
	for _, x := range feed["events"].([]any) {
		ev := at(x, "event").(object)
		typ := ev["type"].(string)
		ids[ev["id"].(string)], c.seen["event "+typ] = true, true
		s, ok := at(webhooks, typ, "post", "requestBody", "content", "application/json", "schema").(object)
		if !ok {
			t.Errorf("the event %s is not in the contract", typ)
			continue
		}
		c.check("event "+typ, "event "+typ, s, ev)
		if typ == EventAccountCreated && whole(ev["owner"]) == owner && whole(at(ev, "data", "invite")) != invite {
			t.Errorf("account.created: invite %v, want %d", at(ev, "data", "invite"), invite)
		}
	}
	c.narrows("/v1/admin/events", "events", "limit=1", nil)
	c.narrows("/v1/admin/events", "events", "after=3", func(x object) bool { return whole(x["seq"]) > 3 })
	c.narrows("/v1/admin/events", "events", "owner="+strconv.FormatInt(owner, 10), func(x object) bool { return whole(at(x, "event", "owner")) == owner })
	if next := feed["next"].(string); c.call("GET", "/v1/admin/events?after="+next, "")["next"] != next {
		t.Error("next moved without an event")
	}
	if !ids[reported[robot]] || ids[reported[owner]] {
		t.Errorf("the feed has the reports %v %v, want the one whose account is still there", ids[reported[robot]], ids[reported[owner]])
	}
	mu.Lock()
	for _, d := range got {
		h := func(name string) string {
			return d.header.Get(at(c.doc, "components", "parameters", name, "name").(string))
		}
		ts, _ := strconv.ParseInt(h("WebhookTimestamp"), 10, 64)
		if !ids[h("WebhookId")] && h("WebhookId") != reported[owner] || h("WebhookSignature") != sign(secret, h("WebhookId"), ts, d.body) {
			t.Errorf("a delivery with the headers %v", d.header)
		}
	}
	if len(got) < len(ids) {
		t.Errorf("%d deliveries of %d events", len(got), len(ids))
	}
	mu.Unlock()

	// A full answer about the usage says so; less than that does not.
	fillUsage(e, store.MaxOwnerUsageRows+1)
	for query, want := range map[string]bool{"": true, "?by=owner": true, "?owner=" + strconv.FormatInt(now, 10): false} {
		if got := c.call("GET", "/v1/admin/usage"+query, "")["truncated"] == true; got != want {
			t.Errorf("usage%s: truncated %v, want %v", query, got, want)
		}
	}

	// Everything the contract names was there.
	left := map[string]bool{}
	for name, op := range c.operations() {
		if !c.seen[name] {
			left[name] = true
		}
		params, _ := op["parameters"].([]any)
		for _, p := range params {
			if n := at(p, "name").(string); n != "id" && !c.seen[name+"?"+n] {
				left[name+"?"+n] = true
			}
		}
		c.unused(name+" body", at(op, "requestBody", "content", "application/json", "schema"), left)
	}
	for typ := range webhooks {
		if !c.seen["event "+typ] {
			left["event "+typ] = true
		}
	}
	for name, s := range at(c.doc, "components", "schemas").(object) {
		c.unused(name, s, left)
	}
	for name := range left {
		t.Errorf("in the contract, but never seen: %s", name)
	}
}

// Every scope reaches exactly the requests the contract gives it.
func TestOperatorContractScopes(t *testing.T) {
	c := readOperatorContract(t)
	hub, doc := map[string]bool{}, map[string]bool{}
	for scope, routes := range auth.OperatorScopes {
		for _, rt := range routes {
			s := fmt.Sprint(rt) // {METHOD path}
			hub[scope+" "+s[1:len(s)-1]] = true
		}
	}
	for name, op := range c.operations() {
		if scope, _ := operatorScope(op); scope != "" {
			doc[scope+" "+name] = true
		}
	}
	for s := range hub {
		if !doc[s] {
			t.Errorf("the hub allows it, the contract does not name it: %s", s)
		}
	}
	for s := range doc {
		if !hub[s] {
			t.Errorf("in the contract, refused by the hub: %s", s)
		}
	}
}

// Every setting has its key in the configuration file and, but for the limits of new accounts, its variable, and both do
// the same; the example file of docs/OPERATOR-API.md is one.
func TestOperatorContractSettings(t *testing.T) {
	c := readOperatorContract(t)
	read := func(file string, env map[string]string) config.Config {
		p := ""
		if file != "" {
			p = filepath.Join(t.TempDir(), "hub.yaml")
			if err := os.WriteFile(p, []byte(file), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		cfg, err := config.Load(p, func(k string) string { return env[k] })
		if err != nil && p != "" && strings.Contains(err.Error(), p) { // not about other settings, which may be missing here
			t.Error(err)
		}
		return cfg
	}
	load := func(file any, env map[string]string) config.Config {
		if file == nil {
			return read("", env)
		}
		b, _ := json.Marshal(file) // JSON is YAML
		return read(string(b), env)
	}
	guide, err := os.ReadFile("../../../docs/OPERATOR-API.md")
	if err != nil {
		t.Fatal(err)
	}
	_, example, _ := strings.Cut(string(guide), "```yaml\n")
	example, _, _ = strings.Cut(example, "```")
	if cfg := read(example, nil); !cfg.Hosted || cfg.Events.Webhook.URL == "" {
		t.Errorf("the example of docs/OPERATOR-API.md reads as %+v", cfg)
	}
	base := load(nil, nil)
	for _, x := range c.doc["x-settings"].([]any) {
		s := x.(object)
		key := s["key"].(string)
		file := s["example"]
		for _, k := range slices.Backward(strings.Split(key, ".")) {
			file = object{k: file}
		}
		fromFile := load(file, nil)
		if reflect.DeepEqual(fromFile, base) {
			t.Errorf("%s changes nothing", key)
		}
		name, ok := s["env"].(string)
		if !ok && !strings.HasPrefix(key, "accounts.defaults.") {
			t.Errorf("%s has no variable", key)
		}
		if ok && !reflect.DeepEqual(load(nil, map[string]string{name: s["envExample"].(string)}), fromFile) {
			t.Errorf("%s does not do what %s does", name, key)
		}
	}
}

func TestOperatorContractSignature(t *testing.T) {
	v := readOperatorContract(t).doc["x-webhook-vector"].(object)
	key, err := config.WebhookKey(v["secret"].(string))
	if err != nil {
		t.Fatal(err)
	}
	ts, _ := strconv.ParseInt(v["timestamp"].(string), 10, 64)
	if got := sign(key, v["id"].(string), ts, []byte(v["body"].(string))); got != v["signature"] {
		t.Errorf("signature %s, want %s", got, v["signature"])
	}
}
