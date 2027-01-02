// SPDX-License-Identifier: Apache-2.0

package server

import (
	"crypto/ecdh"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

// What kinherd-node sends when its computer is used and when nobody uses it any more: the models stay, the chat model gave
// its memory back (node-linux/internal/node/waiting_test.go).
const (
	pcInUse = `{"type":"heartbeat","models":[{"id":"stub-embed","version":"1","task":"image-embedding","backend":"stub-cpu","state":"loaded","memoryMB":1},` +
		`{"id":"rare","version":"1","task":"image-embedding","backend":"stub-cpu","state":"loaded","memoryMB":1},` +
		`{"id":"talk","version":"1","task":"chat","backend":null,"state":"unloaded","local":true}],"queue":0,` +
		`"protections":{"requireCharging":true,"requireIdle":true,"idleMinutes":10,"maxTempC":90,"allowMetered":true,"serving":false,"reason":"user active; serving after 10m0s idle"}}`
	pcLoads = `{"type":"heartbeat","models":[{"id":"stub-embed","version":"1","task":"image-embedding","backend":"stub-cpu","state":"loaded","memoryMB":1},` +
		`{"id":"talk","version":"1","task":"chat","backend":null,"state":"loading","local":true}],"queue":0,` +
		`"protections":{"requireCharging":true,"requireIdle":true,"idleMinutes":10,"maxTempC":90,"allowMetered":true,"serving":false,"reason":"starting: the chat model loads"}}`
	pcFree = `{"type":"heartbeat","models":[{"id":"stub-embed","version":"1","task":"image-embedding","backend":"stub-cpu","state":"loaded","memoryMB":1},` +
		`{"id":"rare","version":"1","task":"image-embedding","backend":"stub-cpu","state":"loaded","memoryMB":1},` +
		`{"id":"talk","version":"1","task":"chat","backend":"llama.cpp","state":"loaded","local":true}],"queue":0,` +
		`"protections":{"requireCharging":true,"requireIdle":true,"idleMinutes":10,"maxTempC":90,"allowMetered":true,"serving":true}}`
)

// pcHub is a hub with credits where alice has the computer "pc", which serves stub-embed, rare and the chat model talk.
// stub-embed is on the market, and the computer is shared with the group that bob is in. stub-embed and rare are packages of
// the hub.
type pcHub struct {
	*env
	named      *strings.Replacer // puts the digests of these packages into a frame
	alice      *acctBrowser
	owner      int64
	job        *ecdh.PrivateKey
	own, group string // keys of alice, and of bob for his groups
	buyer      string // carol's for the market
	runs       atomic.Int32
	outbox     chan any
}

func newPCHub(t *testing.T) *pcHub {
	t.Helper()
	h := &pcHub{outbox: make(chan any)}
	priv, trust := publisher(t)
	h.env = accountEnv(t, func(c *config.Config) {
		trust(c)
		c.Accounts.Registration = store.RegistrationOpen
		c.Groups.Enabled = true
		c.Market.Enabled, c.Market.PriceTable = true, true
		c.Market.MinPrice, c.Market.MaxPrice, c.Market.FeePercent = 1, 100, 15
	})
	installMarketLedger(h.env)
	h.pushTable(`{"version":"t1","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"models":{"stub-embed":1,"rare":1,"talk":1}}`)
	owner := map[string]int64{}
	for _, name := range []string{"alice", "bob", "carol"} {
		b := h.acctBrowser()
		b.register(newAuthenticator(), name, "")
		if name == "alice" {
			h.alice = b
		}
	}
	us, _ := h.st.Users()
	for _, u := range us {
		owner[u.Handle] = u.Owner
	}
	h.owner = owner["alice"]
	h.grant(owner["carol"], "50")
	now := time.Now().UTC().Truncate(time.Second)
	if r := h.do("POST", "/v1/admin/revocations", adminKey, revDoc(t, priv, 1, now, now.Add(24*time.Hour), nil, nil)); r.status != 201 {
		t.Fatalf("revocations: %d %s", r.status, r.body)
	}
	var names []string
	for _, id := range []string{"stub-embed", "rare"} {
		files := pkgFiles(t, priv, id, "1", []byte(id))
		if r := h.do("POST", "/v1/admin/packages", adminKey, tarBytes(files), "Content-Type", "application/x-tar"); r.status != 201 {
			t.Fatalf("upload: %d %s", r.status, r.body)
		}
		names = append(names, `"id":"`+id+`",`, `"id":"`+id+`","manifestSha256":"`+manifestSum(files)+`",`)
	}
	h.named = strings.NewReplacer(names...)
	var free protocol.Heartbeat
	if err := json.Unmarshal([]byte(h.named.Replace(pcFree)), &free); err != nil {
		t.Fatal(err)
	}
	job, id := h.sealedNode(h.owner, "alice.pc", fakenode.Options{Models: free.Models, Protections: free.Protections, Outbox: h.outbox,
		Device:   protocol.Device{Manufacturer: "Example", Model: "PC", OS: "Linux 6.1"},
		Features: []string{"chat-stream", "cancel", "sealed-chat", protocol.FeatureRevocations}, Seen: func(protocol.Run) { h.runs.Add(1) }})
	h.job = job
	h.share("alice.pc", "stub-embed")
	g, err := h.st.CreateGroup(h.owner, "Family")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.st.InviteToGroup(h.owner, g.ID, "bob"); err != nil {
		t.Fatal(err)
	}
	if err := h.st.AnswerGroupInvite(owner["bob"], g.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := h.st.ShareNode(h.owner, g.ID, id, []string{"*"}); err != nil {
		t.Fatal(err)
	}
	h.own = h.reachKey("alice.k", store.KindClient, h.owner, "")
	h.buyer = h.reachKey("carol.k", store.KindClient, owner["carol"], store.ReachMarket)
	_, h.group, err = h.st.CreateKey(h.cfg.KeyPepper, store.NewKey{Name: "bob.k", Kind: store.KindClient, Owner: owner["bob"], Scopes: []string{"*"}, Shared: true})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// says sends frame as the computer does and waits until the hub heard it.
func (h *pcHub) says(frame string) {
	h.t.Helper()
	frame = h.named.Replace(frame)
	var hb protocol.Heartbeat
	if err := json.Unmarshal([]byte(frame), &hb); err != nil {
		h.t.Fatal(err)
	}
	h.outbox <- json.RawMessage(frame)
	for range 500 {
		for _, n := range h.srv.nodes.Snapshot() {
			if n.Name == "alice.pc" && n.Protections != nil && *n.Protections == *hb.Protections && len(n.Models) == len(hb.Models) {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.t.Fatal("the hub did not hear the computer")
}

// reached asks for the computer's models in every way a program has, and checks that each way reaches it, or none does.
func (h *pcHub) reached(when string, want bool) {
	h.t.Helper()
	before := h.runs.Load()
	ways := map[string]func() resp{
		"own key":   func() resp { return h.do("POST", "/v1/models/stub-embed/run", h.own, jpegBytes(h.t)) },
		"own embed": func() resp { return h.do("POST", "/v1/embed?model=stub-embed", h.own, jpegBytes(h.t)) },
		"own chat": func() resp {
			return h.do("POST", "/openai/v1/chat/completions", h.own, []byte(`{"model":"talk","messages":[{"role":"user","content":"hi"}]}`))
		},
		"own sealed": func() resp { r, _ := h.sealedRunTo(h.own, "rare", "alice.pc", h.job, 100); return r },
		"group":      func() resp { return h.do("POST", "/v1/models/rare/run", h.group, jpegBytes(h.t)) },
		"market":     func() resp { r, _ := h.sealedRunTo(h.buyer, "stub-embed", "alice.pc", h.job, 100); return r },
	}
	for name, send := range ways {
		n := h.runs.Load()
		if r := send(); (r.status == 200) != want || (h.runs.Load() > n) != want {
			h.t.Errorf("%s, %s: %d %s, %d requests arrived", when, name, r.status, r.body, h.runs.Load()-n)
		}
	}
	if !want && h.runs.Load() != before {
		h.t.Errorf("%s: %d requests arrived", when, h.runs.Load()-before)
	}
	for key, model := range map[string]string{h.own: "rare", h.group: "rare", h.buyer: "stub-embed"} {
		if _, keys, r := h.sealingKeys(key, model); (len(keys) == 1) != want {
			h.t.Errorf("%s: job keys for %s: %s", when, model, r.body)
		}
		if r := h.do("GET", "/v1/models", key, nil); strings.Contains(string(r.body), `"id":"`+model+`"`) != want {
			h.t.Errorf("%s: models: %s", when, r.body)
		}
		if r := h.do("POST", "/v1/route", key, []byte(`{"model":"`+model+`"}`)); (r.status == 200) != want {
			h.t.Errorf("%s: route: %d %s", when, r.status, r.body)
		}
	}
	if r := h.do("GET", "/openai/v1/models", h.own, nil); strings.Contains(string(r.body), `"talk"`) != want {
		h.t.Errorf("%s: OpenAI models: %s", when, r.body)
	}
	if r := h.do("GET", "/public/v1/market", "", nil); strings.Contains(string(r.body), `"listings":1`) != want || strings.Contains(string(r.body), "stub-embed") != want {
		h.t.Errorf("%s: market: %s", when, r.body)
	}
}

// A computer that is in use lists its models and gets no request, whoever asks; once it is free it gets them again.
func TestWaitingComputerGetsNoRequests(t *testing.T) {
	h := newPCHub(t)
	h.reached("free", true)
	h.says(pcInUse)
	h.reached("in use", false)
	h.says(pcLoads)
	h.reached("loading", false)
	h.says(pcFree)
	h.reached("free again", true)
	h.says(pcInUse)
	h.reached("in use again", false)
}

// A market without the price table counts only the computers that serve, too.
func TestMarketCountsNoWaitingComputer(t *testing.T) {
	e := newMarketEnv(t, nil)
	carol, dave := e.owner("carol"), e.owner("dave")
	e.directNode("free", e.ownerKey("free", store.KindNode, carol), fakenode.Options{Protections: &protocol.Protections{Serving: true}})
	e.directNode("used", e.ownerKey("used", store.KindNode, dave), fakenode.Options{
		Protections: &protocol.Protections{Reason: "user active; serving after 10m0s idle"}})
	e.list("free", "stub-embed", 9000, store.VisibilityMarket)
	e.list("used", "stub-embed", 100, store.VisibilityMarket)
	if r := e.do("GET", "/public/v1/market", "", nil); !strings.Contains(string(r.body), `"listings":1,"minPrice":0.009`) {
		t.Errorf("market: %s", r.body)
	}
}

// The pages list the models of a computer that is in use and say what it waits for. Its owner can offer another model and
// set its price meanwhile; both count once the computer is free.
func TestPagesOfAWaitingComputer(t *testing.T) {
	h := newPCHub(t)
	page := func(path string) string {
		t.Helper()
		res, body := h.alice.get(path)
		if res.StatusCode != 200 {
			t.Fatalf("%s: %d", path, res.StatusCode)
		}
		_, body, _ = strings.Cut(body, "<main")
		return text(body)
	}
	has := func(path, want string, yes bool) {
		t.Helper()
		if p := page(path); strings.Contains(p, want) != yes {
			t.Errorf("%s has %q: %v, want %v: %s", path, want, !yes, yes, p)
		}
	}
	const waits = "aiting until nobody uses this computer for 10 minutes"
	pages := []string{"/account", "/account/devices", "/account/credits", "/account/try"}
	for _, path := range pages {
		has(path, "aiting", false)
	}
	has("/account/credits", "1 device, from 1", true)

	csrf := h.alice.csrf("/account/try")
	h.says(pcInUse)
	has("/account", "stub-embed rare talk W"+waits, true)
	has("/account/devices", "over the LAN W"+waits, true)
	has("/account/credits", "pc online W"+waits+". You can switch a model on for others and set its price now. Others get it only while this device is free.", true)
	has("/account/credits", "Shared, not serving now", true)
	has("/account/credits", "1 device, from 1", false)
	has("/account/try", "pc in use, or just used W"+waits+". stub-embed rare talk", true)
	if r := h.do("GET", "/public/market", "", nil); strings.Contains(string(r.body), `<article class="offer">`) {
		t.Errorf("the market page has an offer: %s", r.body)
	}
	if st, _, _ := h.alice.tryRun(csrf, "stub-embed", "alice.pc", h.job, "image/jpeg", []byte("x")); st != http.StatusNotFound || h.runs.Load() != 0 {
		t.Errorf("a request of the page that was open: %d, %d arrived", st, h.runs.Load())
	}

	tok := h.alice.csrf("/account/credits")
	for _, form := range []url.Values{{"on": {"0", "1"}}, {"price": {"3"}}} {
		form["node"], form["model"] = []string{"alice.pc"}, []string{"rare"}
		if res, body := h.alice.form("/account/credits/share", tok, form); res.StatusCode != http.StatusSeeOther {
			t.Fatalf("%v: %d %s", form, res.StatusCode, body)
		}
	}
	has("/account/credits", "Others pay 3 small", true)
	market := func() string { return string(h.do("GET", "/public/v1/market", "", nil).body) }
	if m := market(); strings.Contains(m, "rare") {
		t.Errorf("on the market while the computer is in use: %s", m)
	}

	h.says(pcLoads)
	has("/account/try", "pc starting Waiting until it has started. stub-embed talk", true)

	h.says(pcFree)
	for _, path := range pages {
		has(path, "aiting", false)
	}
	if m := market(); !strings.Contains(m, `"model":"rare"`) || !strings.Contains(m, `"minPrice":3`) {
		t.Errorf("not on the market once the computer is free: %s", m)
	}
	if st, _, _ := h.alice.tryRun(csrf, "stub-embed", "alice.pc", h.job, "image/jpeg", []byte("x")); st != 200 {
		t.Errorf("the page afterwards: %d", st)
	}
}

// A model that is paused in PUT /v1/listings says so on Credits, also without a suggested price.
func TestCreditsPageOfAPausedModel(t *testing.T) {
	h := newPCHub(t)
	block := func(model string) string {
		t.Helper()
		_, page := h.alice.get("/account/credits")
		return text(blockOf(t, page, shareBlock(keyIDOf(t, h.env, "alice.pc"), model)))
	}
	const (
		paused = `Paused: nobody can use it now, not even you. `
		api    = `"enabled": true in PUT /v1/listings brings it back.`
	)
	set := func(model, enabled string) {
		t.Helper()
		if r := h.do("PUT", "/v1/listings", adminKey, []byte(`{"node":"alice.pc","model":"`+model+`","enabled":`+enabled+`}`)); r.status != 200 {
			t.Fatalf("enabled %s: %d %s", enabled, r.status, r.body)
		}
	}
	set("stub-embed", "false")
	if got := block("stub-embed"); !strings.Contains(got, paused+`When the pause ends, strangers can use it for credits again. Sharing it with the switch below ends the pause, and so does "enabled": true in PUT /v1/listings`) || !strings.Contains(got, "Share Paused") {
		t.Errorf("paused: %s", got)
	}
	set("talk", "false")
	if got := block("talk"); !strings.Contains(got, paused+api+" "+onlySigned) || strings.Contains(got, "Only you can use") {
		t.Errorf("paused, and only for its owner: %s", got)
	}
	h.pushTable(`{"version":"t2","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"models":{"rare":1}}`)
	if got := block("stub-embed"); !strings.Contains(got, paused+api) || !strings.Contains(got, "No suggested price here yet") {
		t.Errorf("paused, without a suggested price: %s", got)
	}
	if r := h.do("POST", "/v1/models/stub-embed/run", h.own, jpegBytes(t)); r.status != 404 {
		t.Errorf("the owner's own request: %d %s", r.status, r.body)
	}
	set("stub-embed", "true")
	if got := block("stub-embed"); strings.Contains(got, "Paused") {
		t.Errorf("resumed: %s", got)
	}
}

// A computer whose only model is a chat model from a file: the Credits page promises nothing about others, offers no switch
// and no price for it, and lets its owner take back a share from before.
func TestCreditsPageOfAChatModelForItsOwner(t *testing.T) {
	h := newPCHub(t)
	const (
		field  = `name="model" value="talk"`
		shared = "Sharing is switched on for it, but has no effect."
	)
	section := func() string {
		t.Helper()
		_, page := h.alice.get("/account/credits")
		_, page, _ = strings.Cut(page, `id="share-h"`)
		page, _, _ = strings.Cut(page, "</section>")
		return page
	}
	talkOnly := func(frame string) string {
		t.Helper()
		var hb map[string]any
		if err := json.Unmarshal([]byte(frame), &hb); err != nil {
			t.Fatal(err)
		}
		hb["models"] = hb["models"].([]any)[2:]
		b, _ := json.Marshal(hb)
		return string(b)
	}
	h.list("alice.pc", "stub-embed", 0, store.VisibilityPrivate) // else the page keeps it listed, as an earlier share
	h.share("alice.pc", "talk")                                  // as the page did before
	for _, frame := range []string{pcInUse, pcFree} {
		h.says(talkOnly(frame))
		p := section()
		_, p, _ = strings.Cut(p, `<div class="name">talk</div>`)
		for _, want := range []string{onlyYou, shared, field, "Switch sharing off"} {
			if !strings.Contains(p, want) {
				t.Errorf("shared before, lacks %q: %s", want, p)
			}
		}
		if strings.Contains(p, "Not offered") { // onlyYou says it
			t.Errorf("the same twice: %s", p)
		}
		if strings.Contains(p, "Shared") || strings.Contains(p, `role="switch" aria-label="Share talk`) || strings.Contains(p, "Your price") {
			t.Errorf("offers talk to others: %s", p)
		}
	}
	tok := h.alice.csrf("/account/credits")
	set := func(on string) (int, string) {
		t.Helper()
		res, page := h.alice.form("/account/credits/share", tok, url.Values{"node": {"alice.pc"}, "model": {"talk"}, "on": {on}})
		return res.StatusCode, page
	}
	if st, _ := set("0"); st != http.StatusSeeOther {
		t.Fatalf("switch off: %d", st)
	}
	if st, page := set("1"); st != http.StatusBadRequest || !strings.Contains(page, `<p class="error">talk: `+onlyYou) {
		t.Errorf("switched on for others: %d", st)
	}
	h.says(talkOnly(pcInUse))
	p := section()
	_, device, _ := strings.Cut(p, "Waiting until nobody uses this computer")
	if !strings.Contains(device, onlyYou) || strings.Contains(device, shared) || strings.Contains(device, field) {
		t.Errorf("talk alone: %s", p)
	}
	if strings.Contains(device, "for others") || strings.Contains(device, "Others get it only while") {
		t.Errorf("a promise for a model that others never get: %s", p)
	}
}
