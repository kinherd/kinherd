// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/recipe"
	"kinherd.dev/hub/server/internal/signing"
	"kinherd.dev/hub/server/internal/store"
)

const provRecipeYAML = `schema: 1
id: %ID%
version: 2
title: Group chat model
match: {manufacturer: TCL}
node: {adapter: android}
models: [{id: stub-embed, version: 1.0.0}]
author: test
`

type provEnv struct {
	*env
	priv                       ed25519.PrivateKey
	alice, bob, carol          int64 // alice owns the group, bob is a member, carol is outside it
	aliceKey, bobKey, carolKey string
	bobNode, aliceNode         int64
	group                      int64
	browsers                   map[string]*acctBrowser
}

func provisionEnv(t *testing.T, on bool) *provEnv {
	t.Helper()
	priv, trust := publisher(t)
	e := accountEnv(t, func(c *config.Config) {
		trust(c)
		c.Accounts.Registration = store.RegistrationOpen
		c.Groups.Enabled, c.Groups.Provision = true, on
	})
	p := &provEnv{env: e, priv: priv, browsers: map[string]*acctBrowser{}}
	for _, h := range []string{"alice", "bob", "carol"} {
		b := e.acctBrowser()
		b.register(newAuthenticator(), h, "")
		p.browsers[h] = b
	}
	users, _ := e.st.Users()
	for _, u := range users {
		switch u.Handle {
		case "alice":
			p.alice = u.Owner
		case "bob":
			p.bob = u.Owner
		case "carol":
			p.carol = u.Owner
		}
	}
	p.aliceKey, p.bobKey, p.carolKey = e.ownerKey("alice-app", "client", p.alice), e.ownerKey("bob-app", "client", p.bob), e.ownerKey("carol-app", "client", p.carol)
	g, err := e.st.CreateGroup(p.alice, "Family")
	if err != nil {
		t.Fatal(err)
	}
	p.group = g.ID
	if err := e.st.InviteToGroup(p.alice, g.ID, "bob"); err != nil {
		t.Fatal(err)
	}
	if err := e.st.AnswerGroupInvite(p.bob, g.ID, true); err != nil {
		t.Fatal(err)
	}
	p.bobNode = p.nodeKey("bob.tv", p.bob)
	p.aliceNode = p.nodeKey("alice.mac", p.alice)
	p.storeRecipe("group-chat", priv)
	return p
}

func (p *provEnv) nodeKey(name string, owner int64) int64 {
	p.t.Helper()
	k, _, err := p.st.CreateKey(p.cfg.KeyPepper, store.NewKey{Name: name, Kind: store.KindNode, Owner: owner})
	if err != nil {
		p.t.Fatal(err)
	}
	return k.ID
}

// storeRecipe stores recipe id signed by priv, whether or not the hub trusts that key.
func (p *provEnv) storeRecipe(id string, priv ed25519.PrivateKey) *recipe.Recipe {
	p.t.Helper()
	r, err := recipe.Parse(signedRecipe(p.t, priv, strings.ReplaceAll(provRecipeYAML, "%ID%", id)))
	if err != nil {
		p.t.Fatal(err)
	}
	if err := p.st.AddRecipe(store.StoredRecipe{ID: r.ID, Version: r.Version, Title: r.Title, Doc: string(r.Canonical()), KeyID: r.KeyID(), Source: "upload"}, false); err != nil {
		p.t.Fatal(err)
	}
	p.srv.recipesChanged()
	return r
}

func (p *provEnv) call(method, path, key string, body any) resp {
	p.t.Helper()
	var b []byte
	if body != nil {
		b, _ = json.Marshal(body)
	}
	return p.do(method, path, key, b, "Content-Type", "application/json")
}

func (p *provEnv) create(key string, mut func(map[string]any)) resp {
	p.t.Helper()
	in := map[string]any{"recipeId": "group-chat", "recipeVersion": 2, "capacity": map[string]any{"nodes": 2, "minTps": 5},
		"privacyClass": "public-content", "creditsOffered": 0, "validUntil": time.Now().Add(7 * 24 * time.Hour).Format(time.RFC3339), "note": "card texts"}
	if mut != nil {
		mut(in)
	}
	return p.call("POST", "/v1/groups/"+strconv.FormatInt(p.group, 10)+"/provision-requests", key, in)
}

func provID(t *testing.T, r resp) string {
	t.Helper()
	if r.status != 201 {
		t.Fatalf("create: %d %s", r.status, r.body)
	}
	return strconv.FormatInt(int64(r.json(t)["id"].(float64)), 10)
}

func TestProvisionOffAnswers404(t *testing.T) {
	p := provisionEnv(t, false)
	g := strconv.FormatInt(p.group, 10)
	for _, c := range [][2]string{{"GET", "/v1/groups/" + g + "/provision-requests"}, {"POST", "/v1/groups/" + g + "/provision-requests"},
		{"GET", "/v1/provision-requests/1"}, {"POST", "/v1/provision-requests/1/optins"}, {"PATCH", "/v1/provision-requests/1/optins/1"},
		{"DELETE", "/v1/provision-requests/1/optins/1"}, {"POST", "/v1/provision-requests/1/close"}} {
		if r := p.call(c[0], c[1], p.aliceKey, map[string]any{}); r.status != 404 {
			t.Errorf("%s %s with provision off: %d %s", c[0], c[1], r.status, r.body)
		}
	}
	b := p.browsers["alice"]
	if res, _ := b.get("/account/api/groups/" + g + "/provision-requests"); res.StatusCode != 404 {
		t.Errorf("account API with provision off: %d", res.StatusCode)
	}
}

func TestProvisionCreateRules(t *testing.T) {
	p := provisionEnv(t, true)
	_, other, _ := signing.GenerateKey()
	p.storeRecipe("untrusted-chat", other)
	cases := []struct {
		name   string
		key    string
		mut    func(map[string]any)
		status int
	}{
		{"member", p.bobKey, nil, 403},
		{"outsider", p.carolKey, nil, 404},
		{"personal", p.aliceKey, func(m map[string]any) { m["privacyClass"] = "personal" }, 400},
		{"no class", p.aliceKey, func(m map[string]any) { delete(m, "privacyClass") }, 400},
		{"credits", p.aliceKey, func(m map[string]any) { m["creditsOffered"] = 10 }, 400},
		{"31 days", p.aliceKey, func(m map[string]any) { m["validUntil"] = time.Now().Add(31 * 24 * time.Hour).Format(time.RFC3339) }, 400},
		{"no validUntil", p.aliceKey, func(m map[string]any) { delete(m, "validUntil") }, 400},
		{"unknown recipe", p.aliceKey, func(m map[string]any) { m["recipeId"] = "nope" }, 400},
		{"wrong version", p.aliceKey, func(m map[string]any) { m["recipeVersion"] = 1 }, 400},
		{"untrusted signer", p.aliceKey, func(m map[string]any) { m["recipeId"] = "untrusted-chat" }, 400},
		{"unknown field", p.aliceKey, func(m map[string]any) { m["price"] = 1 }, 400},
	}
	for _, c := range cases {
		if r := p.create(c.key, c.mut); r.status != c.status {
			t.Errorf("%s: %d %s", c.name, r.status, r.body)
		}
	}
	// node keys and the operator's admin key are not accounts' client keys
	if r := p.create(adminKey, nil); r.status != 403 {
		t.Errorf("admin key: %d %s", r.status, r.body)
	}
	r := p.create(p.aliceKey, nil)
	id := provID(t, r)
	out := r.json(t)
	rows, _ := p.st.RecipeVersions("group-chat")
	stored := []byte(rows[0].Doc)
	jcs, _ := signing.CanonicalJSON(stored)
	if !bytes.Equal(jcs, stored) {
		t.Fatal("stored recipe is not canonical")
	}
	if want := sha256Hex(stored); out["recipeSha256"] != want {
		t.Fatalf("digest %v, want %s", out["recipeSha256"], want)
	}
	req := out["request"].(map[string]any)
	if req["status"] != "open" || req["creditsOffered"].(float64) != 0 || req["capacityNodes"].(float64) != 2 ||
		len(req["models"].([]any)) != 1 || req["models"].([]any)[0] != "stub-embed@1.0.0" {
		t.Fatalf("request %v", req)
	}
	// one open request per recipe id, at most three per group
	if r := p.create(p.aliceKey, nil); r.status != 409 {
		t.Fatalf("second for the same recipe: %d %s", r.status, r.body)
	}
	for _, rid := range []string{"chat-b", "chat-c", "chat-d"} {
		p.storeRecipe(rid, p.priv)
	}
	provID(t, p.create(p.aliceKey, func(m map[string]any) { m["recipeId"] = "chat-b" }))
	provID(t, p.create(p.aliceKey, func(m map[string]any) { m["recipeId"] = "chat-c" }))
	if r := p.create(p.aliceKey, func(m map[string]any) { m["recipeId"] = "chat-d" }); r.status != 409 {
		t.Fatalf("fourth open request: %d %s", r.status, r.body)
	}
	// close: not by a member; by the requester; then the slot is free again
	if r := p.call("POST", "/v1/provision-requests/"+id+"/close", p.bobKey, nil); r.status != 403 {
		t.Fatalf("member close: %d %s", r.status, r.body)
	}
	if r := p.call("POST", "/v1/provision-requests/"+id+"/close", p.carolKey, nil); r.status != 404 {
		t.Fatalf("outsider close: %d %s", r.status, r.body)
	}
	if r := p.call("POST", "/v1/provision-requests/"+id+"/close", p.aliceKey, nil); r.status != 200 || r.json(t)["request"].(map[string]any)["status"] != "closed" {
		t.Fatalf("close: %d %s", r.status, r.body)
	}
	if r := p.call("POST", "/v1/provision-requests/"+id+"/close", p.aliceKey, nil); r.status != 409 {
		t.Fatalf("close twice: %d %s", r.status, r.body)
	}
	provID(t, p.create(p.aliceKey, func(m map[string]any) { m["recipeId"] = "chat-d" }))
	// list: members see the open requests, outsiders nothing
	g := strconv.FormatInt(p.group, 10)
	if r := p.call("GET", "/v1/groups/"+g+"/provision-requests", p.bobKey, nil); r.status != 200 || len(r.json(t)["requests"].([]any)) != 3 {
		t.Fatalf("member list: %d %s", r.status, r.body)
	}
	if r := p.call("GET", "/v1/groups/"+g+"/provision-requests", p.carolKey, nil); r.status != 404 {
		t.Fatalf("outsider list: %d %s", r.status, r.body)
	}
	p.waitEvents(t, p.alice, "provision-requested", "provision-closed")
	p.waitOutbox(t, EventProvisionRequested, EventProvisionClosed)
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestProvisionOptinsAPI(t *testing.T) {
	p := provisionEnv(t, true)
	id := provID(t, p.create(p.aliceKey, nil))
	optins := "/v1/provision-requests/" + id + "/optins"
	bobNode := strconv.FormatInt(p.bobNode, 10)
	bad := []struct {
		name   string
		key    string
		body   any
		status int
	}{
		{"outsider", p.carolKey, map[string]any{"nodeKeyId": p.bobNode}, 404},
		{"someone else's device", p.bobKey, map[string]any{"nodeKeyId": p.aliceNode}, 403},
		{"maxPerHour 0..600", p.bobKey, map[string]any{"nodeKeyId": p.bobNode, "limits": map[string]any{"maxPerHour": 601}}, 400},
		{"hours HH:MM", p.bobKey, map[string]any{"nodeKeyId": p.bobNode, "limits": map[string]any{"hours": map[string]any{"from": "7", "to": "09:00"}}}, 400},
		{"wifiOnly bool", p.bobKey, map[string]any{"nodeKeyId": p.bobNode, "limits": map[string]any{"wifiOnly": "yes"}}, 400},
		{"unknown limit", p.bobKey, map[string]any{"nodeKeyId": p.bobNode, "limits": map[string]any{"gpu": true}}, 400},
	}
	for _, c := range bad {
		if r := p.call("POST", optins, c.key, c.body); r.status != c.status {
			t.Errorf("%s: %d %s", c.name, r.status, r.body)
		}
	}
	r := p.call("POST", optins, p.bobKey, map[string]any{"nodeKeyId": p.bobNode, "limits": map[string]any{"wifiOnly": true, "chargingOnly": true,
		"hours": map[string]any{"from": "22:00", "to": "07:00"}}})
	if r.status != 201 {
		t.Fatalf("opt-in: %d %s", r.status, r.body)
	}
	x := r.json(t)["optin"].(map[string]any)
	lim := x["limits"].(map[string]any)
	if x["status"] != "offered" || lim["maxPerHour"].(float64) != 60 || lim["wifiOnly"] != true || x["node"] != "tv" {
		t.Fatalf("opt-in %v", x)
	}
	if r := p.call("POST", optins, p.bobKey, map[string]any{"nodeKeyId": p.bobNode}); r.status != 409 {
		t.Fatalf("opt in twice: %d %s", r.status, r.body)
	}
	if r := p.call("POST", optins, p.aliceKey, map[string]any{"nodeKeyId": p.aliceNode}); r.status != 201 {
		t.Fatalf("the group owner's own device: %d %s", r.status, r.body)
	}
	// details: counts for everyone; device names only for the requester and the device's owner
	details := func(key string) map[string]any {
		t.Helper()
		r := p.call("GET", "/v1/provision-requests/"+id, key, nil)
		if r.status != 200 {
			t.Fatalf("details: %d %s", r.status, r.body)
		}
		return r.json(t)
	}
	if r := p.call("GET", "/v1/provision-requests/"+id, p.carolKey, nil); r.status != 404 {
		t.Fatalf("outsider details: %d", r.status)
	}
	a := details(p.aliceKey)
	if a["optins"].(map[string]any)["offered"].(float64) != 2 || len(a["devices"].([]any)) != 2 {
		t.Fatalf("requester details: %v", a)
	}
	// a second member sees counts and their own opt-ins, never bob's device
	dan := p.registerMember(t, "dan")
	danKey := p.ownerKey("dan-app", "client", dan)
	d := details(danKey)
	raw, _ := json.Marshal(d)
	if d["devices"] != nil || len(d["mine"].([]any)) != 0 || d["optins"].(map[string]any)["offered"].(float64) != 2 || strings.Contains(string(raw), "tv") || strings.Contains(string(raw), "mac") {
		t.Fatalf("another member's view: %s", raw)
	}
	b := details(p.bobKey)
	if b["devices"] != nil || len(b["mine"].([]any)) != 1 || strings.Contains(mustJSON(b), "mac") {
		t.Fatalf("device owner's view: %v", b)
	}
	// PATCH limits: own opt-in only
	path := optins + "/" + bobNode
	if r := p.call("PATCH", path, p.aliceKey, map[string]any{"limits": map[string]any{"maxPerHour": 5}}); r.status != 404 {
		t.Fatalf("someone else's limits: %d %s", r.status, r.body)
	}
	if r := p.call("PATCH", path, p.bobKey, map[string]any{"limits": map[string]any{"maxPerHour": 0, "wifiOnly": false}}); r.status != 200 ||
		r.json(t)["optin"].(map[string]any)["limits"].(map[string]any)["maxPerHour"].(float64) != 60 {
		t.Fatalf("patch: %d %s", r.status, r.body)
	}
	if r := p.call("PATCH", path, p.bobKey, map[string]any{"limits": map[string]any{"maxPerHour": 1000}}); r.status != 400 {
		t.Fatalf("patch 1000: %d %s", r.status, r.body)
	}
	// DELETE: withdraw
	if r := p.call("DELETE", path, p.aliceKey, nil); r.status != 404 {
		t.Fatalf("withdrew someone else's device: %d %s", r.status, r.body)
	}
	r = p.call("DELETE", path, p.bobKey, nil)
	if r.status != 200 || r.json(t)["optin"].(map[string]any)["status"] != "withdrawn" || r.json(t)["optin"].(map[string]any)["withdrawnAt"] == nil {
		t.Fatalf("withdraw: %d %s", r.status, r.body)
	}
	if r := p.call("DELETE", path, p.bobKey, nil); r.status != 404 {
		t.Fatalf("withdraw twice: %d %s", r.status, r.body)
	}
	if c := details(p.bobKey)["optins"].(map[string]any); c["offered"].(float64) != 1 || c["withdrawn"].(float64) != 1 {
		t.Fatalf("counts after withdraw: %v", c)
	}
	// closed: no more opt-ins
	if r := p.call("POST", "/v1/provision-requests/"+id+"/close", p.aliceKey, nil); r.status != 200 {
		t.Fatal(r.status)
	}
	if r := p.call("POST", optins, p.bobKey, map[string]any{"nodeKeyId": p.bobNode}); r.status != 409 {
		t.Fatalf("opt-in to a closed request: %d %s", r.status, r.body)
	}
	p.waitEvents(t, p.bob, "provision-optin", "provision-withdrawn")
	p.waitOutbox(t, EventProvisionOptin, EventProvisionWithdrawn)
}

func TestProvisionExpiredIsClosed(t *testing.T) {
	p := provisionEnv(t, true)
	id := provID(t, p.create(p.aliceKey, nil))
	if r := p.call("POST", "/v1/provision-requests/"+id+"/optins", p.bobKey, map[string]any{"nodeKeyId": p.bobNode}); r.status != 201 {
		t.Fatal(r.status)
	}
	if _, err := p.st.DB().Exec(`UPDATE provision_requests SET valid_until=? WHERE id=?`, time.Now().Add(-time.Minute).UnixMilli(), id); err != nil {
		t.Fatal(err)
	}
	r := p.call("GET", "/v1/provision-requests/"+id, p.bobKey, nil)
	if r.status != 200 || r.json(t)["request"].(map[string]any)["status"] != "expired" || r.json(t)["optins"].(map[string]any)["withdrawn"].(float64) != 1 {
		t.Fatalf("expired: %d %s", r.status, r.body)
	}
	g := strconv.FormatInt(p.group, 10)
	if r := p.call("GET", "/v1/groups/"+g+"/provision-requests", p.bobKey, nil); len(r.json(t)["requests"].([]any)) != 0 {
		t.Fatalf("expired request listed: %s", r.body)
	}
	if r := p.call("POST", "/v1/provision-requests/"+id+"/close", p.aliceKey, nil); r.status != 409 {
		t.Fatalf("close an expired request: %d", r.status)
	}
	if r := p.create(p.aliceKey, nil); r.status != 201 {
		t.Fatalf("a new request after expiry: %d %s", r.status, r.body)
	}
	p.waitEvents(t, p.alice, "provision-closed")
}

// The list shows the viewer's connected devices that the recipe matches.
func TestProvisionMatches(t *testing.T) {
	p := provisionEnv(t, true)
	id := provID(t, p.create(p.aliceKey, nil))
	_, tok, err := p.st.CreateKey(p.cfg.KeyPepper, store.NewKey{Name: "bob.living-room", Kind: store.KindNode, Owner: p.bob})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		_ = fakenode.Run(ctx, fakenode.Options{HubURL: p.ts.URL, Token: tok, Device: tvDevice(), Models: fakenode.DefaultModels()})
	}()
	for i := 0; i < 300 && len(p.srv.nodes.WSNodes()) == 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	g := strconv.FormatInt(p.group, 10)
	list := func(key string) []any {
		r := p.call("GET", "/v1/groups/"+g+"/provision-requests", key, nil)
		reqs := r.json(t)["requests"].([]any)
		if len(reqs) != 1 {
			t.Fatalf("list: %s", r.body)
		}
		return reqs[0].(map[string]any)["matches"].([]any)
	}
	if m := list(p.bobKey); len(m) != 1 || m[0].(map[string]any)["node"] != "living-room" {
		t.Fatalf("bob's matches: %v", m)
	}
	if m := list(p.aliceKey); len(m) != 0 {
		t.Fatalf("alice sees bob's device as a match: %v", m)
	}
	if r := p.call("GET", "/v1/provision-requests/"+id, p.bobKey, nil); len(r.json(t)["matches"].([]any)) != 1 {
		t.Fatalf("details matches: %s", r.body)
	}
}

// The same API on /account/api with the session: CSRF token and Origin on every change.
func TestProvisionAccountAPI(t *testing.T) {
	p := provisionEnv(t, true)
	b := p.browsers["alice"]
	tok := b.csrf("/account")
	g := strconv.FormatInt(p.group, 10)
	in := map[string]any{"recipeId": "group-chat", "recipeVersion": 2, "privacyClass": "public-content", "validUntil": time.Now().Add(time.Hour).Format(time.RFC3339)}
	if st, _ := b.api("/account/api/groups/"+g+"/provision-requests", "wrong", in); st != 403 {
		t.Fatalf("without the CSRF token: %d", st)
	}
	st, out := b.api("/account/api/groups/"+g+"/provision-requests", tok, in)
	if st != 201 || len(out["recipeSha256"].(string)) != 64 {
		t.Fatalf("create: %d %v", st, out)
	}
	id := strconv.FormatInt(int64(out["id"].(float64)), 10)
	if res, body := b.get("/account/api/provision-requests/" + id); res.StatusCode != 200 || !strings.Contains(body, `"devices":[]`) {
		t.Fatalf("details: %d %s", res.StatusCode, body)
	}
	if st, _ := b.api("/account/api/provision-requests/"+id+"/optins", tok, map[string]any{"nodeKeyId": p.aliceNode}); st != 201 {
		t.Fatalf("opt-in: %d", st)
	}
	path := "/account/api/provision-requests/" + id + "/optins/" + strconv.FormatInt(p.aliceNode, 10)
	patch := func(csrf, origin string) int {
		hdr := map[string]string{"X-CSRF-Token": csrf}
		if origin != "" {
			hdr["Origin"] = origin
		}
		res, _ := b.do(http.MethodPatch, path, "application/json", strings.NewReader(`{"limits":{"maxPerHour":10}}`), hdr)
		return res.StatusCode
	}
	if st := patch("", testOrigin); st != 403 {
		t.Fatalf("PATCH without the token: %d", st)
	}
	if st := patch(tok, ""); st != 403 {
		t.Fatalf("PATCH without an Origin: %d", st)
	}
	if st := patch(tok, "https://evil.test"); st != 403 {
		t.Fatalf("PATCH from another origin: %d", st)
	}
	if st := patch(tok, testOrigin); st != 200 {
		t.Fatalf("PATCH: %d", st)
	}
	res, _ := b.do(http.MethodDelete, path, "", nil, map[string]string{"X-CSRF-Token": tok, "Origin": testOrigin})
	if res.StatusCode != 200 {
		t.Fatalf("DELETE: %d", res.StatusCode)
	}
	// signed out: 401
	anon := p.acctBrowser()
	if res, _ := anon.get("/account/api/provision-requests/" + id); res.StatusCode != 401 {
		t.Fatalf("signed out: %d", res.StatusCode)
	}
}

func (p *provEnv) registerMember(t *testing.T, h string) int64 {
	t.Helper()
	b := p.acctBrowser()
	b.register(newAuthenticator(), h, "")
	var u store.User
	users, _ := p.st.Users()
	for _, x := range users {
		if x.Handle == h {
			u = x
		}
	}
	if err := p.st.InviteToGroup(p.alice, p.group, h); err != nil {
		t.Fatal(err)
	}
	if err := p.st.AnswerGroupInvite(u.Owner, p.group, true); err != nil {
		t.Fatal(err)
	}
	return u.Owner
}

func (p *provEnv) waitEvents(t *testing.T, owner int64, names ...string) {
	t.Helper()
	evs, err := p.st.AccountEvents(owner, 200)
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]bool{}
	for _, e := range evs {
		have[e.Event] = true
	}
	for _, n := range names {
		if !have[n] {
			t.Errorf("no account event %s for owner %d", n, owner)
		}
	}
}

func (p *provEnv) waitOutbox(t *testing.T, types ...string) {
	t.Helper()
	evs, err := p.st.EventsAfter(0, 1000, store.AllOwners)
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]bool{}
	for _, e := range evs {
		have[e.Type] = true
		if strings.HasPrefix(e.Type, "provision.") && (strings.Contains(string(e.Body), "alice") || strings.Contains(string(e.Body), "bob")) {
			t.Errorf("event carries a name: %s", e.Body)
		}
	}
	for _, typ := range types {
		if !have[typ] {
			t.Errorf("no outbox event %s", typ)
		}
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
