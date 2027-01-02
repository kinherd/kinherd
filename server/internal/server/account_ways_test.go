// SPDX-License-Identifier: Apache-2.0

package server

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

// The overview of a hosted hub with credits: "Use your own devices" and "Use the market".

// waysPage is alice's overview on such a hub, which suggests 10 for clip-l14-336 and 4 for stub-embed.
type waysPage struct {
	*env
	b     *acctBrowser
	owner int64
}

func newWaysPage(t *testing.T) *waysPage {
	t.Helper()
	e, _ := creditsUIEnv(t, func(c *config.Config) {
		c.Hosted = true
		c.Market.MinPrice, c.Market.MaxPrice = 1, 100
	})
	e.srv.setLedger(e.st)
	e.srv.sameNetHook = func(string, string) bool { return false } // everybody here is on one computer
	e.pushTable(`{"version":"t1","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"models":{"clip-l14-336":10,"stub-embed":4}}`)
	p := &waysPage{env: e}
	p.b, p.owner = creditsUser(e, "alice")
	return p
}

// device connects a node of owner that reports models and serves them, unless it says why not.
func (p *waysPage) device(owner int64, name, paused string, models ...string) {
	p.t.Helper()
	o := fakenode.Options{Models: []protocol.Model{}, Protections: &protocol.Protections{Serving: paused == "", Reason: paused}}
	for _, m := range models {
		o.Models = append(o.Models, protocol.Model{ID: m, Version: "1", Task: "image-embedding", Backend: "stub-cpu", State: "loaded"})
	}
	p.sealedNode(owner, name, o)
}

// key creates a key with the page's form and returns its secret.
func (p *waysPage) key(name string, form url.Values) string {
	p.t.Helper()
	v := url.Values{"name": {name}}
	for k := range form {
		v[k] = form[k]
	}
	_, body := p.b.form("/account/keys", p.b.csrf("/account"), v)
	secret := secretRE.FindString(body)
	if secret == "" {
		p.t.Fatalf("no key: %s", text(body))
	}
	return secret
}

// show is the state of both ways and what somebody reads in their section.
func (p *waysPage) show() (own, market, read string) {
	p.t.Helper()
	p.st.Flush() // when a key was last used
	_, body := p.b.get("/account")
	_, section, ok := strings.Cut(body, `aria-labelledby="ways-h">`)
	if !ok {
		p.t.Fatalf("no two ways: %s", body)
	}
	section, _, _ = strings.Cut(section, "</section>")
	attr := func(name string) string {
		_, v, _ := strings.Cut(section, name+`="`)
		v, _, _ = strings.Cut(v, `"`)
		return v
	}
	return attr("data-own"), attr("data-market"), text(section)
}

func (p *waysPage) want(own, market string, has, hasNot []string) {
	p.t.Helper()
	gotOwn, gotMarket, read := p.show()
	if gotOwn != own || gotMarket != market {
		p.t.Errorf("own %q, market %q; want %q, %q", gotOwn, gotMarket, own, market)
	}
	for _, s := range has {
		if !strings.Contains(read, s) {
			p.t.Errorf("lacks %q: %s", s, read)
		}
	}
	for _, s := range hasNot {
		if strings.Contains(read, s) {
			p.t.Errorf("says %q: %s", s, read)
		}
	}
}

func TestOverviewOwnDevices(t *testing.T) {
	p := newWaysPage(t)
	p.want("none", "empty", []string{"Get started", "Use your own devices", "Free, no credits", "You have no device yet", "Add a device", "Use the market",
		"Your app needs a key with the switch May use other accounts' devices on"}, []string{"Try a request", "Ready now"})

	if _, _, err := p.st.CreateKey(p.cfg.KeyPepper, store.NewKey{Name: "alice.old", Kind: store.KindNode, Owner: p.owner}); err != nil {
		t.Fatal(err)
	}
	p.want("offline", "empty", []string{"None of your devices is connected now"}, []string{"You have no device yet"})

	p.device(p.owner, "alice.new", "")
	p.want("empty", "empty", []string{"Connected, but no model is ready", "add a chat model"}, []string{"Ready now", "None of your devices"})

	p.ownerNode(p.owner, "alice.before-sealing", []string{"clip-l14-336"}) // a hosted hub sends it nothing
	p.want("waiting", "empty", []string{"Connected, but no model is served now."}, []string{"Ready now", "no model is ready"})

	p.device(p.owner, "alice.phone", "on battery; screen on", "clip-l14-336")
	p.want("waiting", "empty", []string{"phone is waiting until it is plugged in and its screen is off. Its models: clip-l14-336 ."}, []string{"Ready now", "no model is ready"})

	p.device(p.owner, "alice.tv", "", "a", "b", "c", "d", "e")
	p.want("ready", "empty", []string{"Ready now: a , b , c and 2 more.", "Your app needs a key to use them"}, []string{"Connected, but", "Try a request"})

	secret := p.key("laptop", nil)
	p.want("ready", "empty", []string{"Get started", "Try a request", testOrigin + "/v1/models", "None of your keys may use other accounts' devices yet"}, []string{"Your app needs a key"})
	if r := p.do("GET", "/v1/models", secret, nil); r.status != 200 {
		t.Fatalf("models: %d %s", r.status, r.body)
	}
	p.want("ready", "empty", []string{"Two ways to use models", "Ready now: a , b , c and 2 more."}, []string{"Get started", "Try a request"})
}

// Older Linux and Mac nodes, and some apps, list no model while they wait.
func TestOverviewPausedDeviceListsNoModel(t *testing.T) {
	p := newWaysPage(t)
	p.sealedNode(p.owner, "alice.quiet", fakenode.Options{Models: []protocol.Model{}, Protections: &protocol.Protections{}})
	p.want("waiting", "empty", []string{"quiet is waiting."}, []string{"no model is ready", "Its models"})
	p.device(p.owner, "alice.pc", "on battery")
	p.want("waiting", "empty", []string{"pc is waiting until it is plugged in."}, []string{"no model is ready"})
	p.device(p.owner, "alice.studio", "on battery", "clip-l14-336")
	p.want("waiting", "empty", []string{"studio is waiting until it is plugged in. Its models: clip-l14-336 ."}, []string{"pc is waiting"})
}

// A node that refuses sealed chats gets none from a hosted hub, so its chat model is not ready.
func TestOverviewNodeTooOldForChats(t *testing.T) {
	const update = "A computer of yours runs a version of the node that cannot answer chats here. Update the node on it."
	p := newWaysPage(t)
	chat := fakenode.Options{Device: protocol.Device{Manufacturer: "Example", Model: "PC", OS: "Linux 6"},
		Models: []protocol.Model{{ID: "my-chat", Version: "1", Task: protocol.TaskChat, Backend: "llama-server", State: "loaded"}}}
	p.sealedNode(p.owner, "alice.old", chat)
	p.want("waiting", "empty", []string{"Connected, but no model is served now.", update}, []string{"Ready now", "my-chat"})

	p.device(p.owner, "alice.tv", "", "clip-l14-336")
	p.want("ready", "empty", []string{"Ready now: clip-l14-336 .", update}, []string{"my-chat"})

	chat.Features = []string{featureSealedChat}
	p.sealedNode(p.owner, "alice.new", chat)
	p.want("ready", "empty", []string{"Ready now: clip-l14-336 , my-chat .", update}, nil)
}

func TestOverviewMarket(t *testing.T) {
	p := newWaysPage(t)
	_, bob := creditsUser(p.env, "bob")
	p.grant(p.owner, "20")
	p.device(bob, "bob.tv", "", "clip-l14-336", "stub-embed", "bobs-own")
	p.want("none", "empty", []string{"Credits available: 20", "Nobody else offers a model now."}, []string{"clip", "stub", "bobs-own"})

	p.share("bob.tv", "clip-l14-336")
	p.share("bob.tv", "stub-embed")
	p.want("none", "open", []string{"On offer now: clip-l14-336 , stub-embed . Credits for a small request: from 4."}, []string{"Nobody", "bobs-own", "bob"})

	// the models that the account itself offers are not other people's
	p.list("bob.tv", "stub-embed", 0, store.VisibilityPrivate)
	p.device(p.owner, "alice.tv", "", "stub-embed")
	p.share("alice.tv", "stub-embed")
	p.want("ready", "open", []string{"On offer now: clip-l14-336 . Credits for a small request: from 10."}, nil)
}

// links are the addresses that the overview links to outside the menu.
func (p *waysPage) links(want map[string]bool) {
	p.t.Helper()
	_, body := p.b.get("/account")
	_, main, _ := strings.Cut(body, "<main")
	for href, has := range want {
		if strings.Contains(main, `href="`+href+`"`) != has {
			p.t.Errorf("a link to %s: %v, want %v", href, !has, has)
		}
	}
}

// Each way leads to its page: a device that is ready to the page to try it, an offer to the market page.
func TestOverviewLinksToBothPages(t *testing.T) {
	p := newWaysPage(t)
	p.device(p.owner, "alice.tv", "on battery", "clip-l14-336")
	p.links(map[string]bool{"/account/try": false, "/public/market": false})
	p.device(p.owner, "alice.pc", "", "stub-embed")
	p.want("ready", "empty", []string{"Ready now: stub-embed . Try it here in the browser. You need no key for that."}, nil)
	p.links(map[string]bool{"/account/try": true, "/public/market": false})
	_, bob := creditsUser(p.env, "bob")
	p.device(bob, "bob.tv", "", "clip-l14-336")
	p.share("bob.tv", "clip-l14-336")
	p.want("ready", "open", []string{"from 10. All models and prices"}, nil)
	p.links(map[string]bool{"/account/try": true, "/public/market": true})
}

// The guide of somebody without a device ends with the first request on the market, not with a list of models.
func TestOverviewGuideEndsWithoutADevice(t *testing.T) {
	p := newWaysPage(t)
	p.grant(p.owner, "20")
	_, bob := creditsUser(p.env, "bob")
	job, _ := p.sealedNode(bob, "bob.tv", fakenode.Options{})
	p.share("bob.tv", "stub-embed")
	list := func(secret string) {
		t.Helper()
		if r := p.do("GET", "/v1/models", secret, nil); r.status != 200 {
			t.Fatalf("models: %d %s", r.status, r.body)
		}
	}
	secret := p.key("laptop", nil)
	list(secret)
	p.want("none", "open", []string{"Get started", "None of your keys may use other accounts' devices yet"}, []string{"Try a request"})

	keys, err := p.st.OwnerKeys(p.owner, false)
	if err != nil || len(keys) != 1 {
		t.Fatal(keys, err)
	}
	if r, _ := p.b.form(fmt.Sprintf("/account/credits/keys/%d/reach", keys[0].ID), p.b.csrf("/account/credits"), url.Values{"reach": {store.ReachMarket}}); r.StatusCode >= 400 {
		t.Fatalf("switch: %d", r.StatusCode)
	}
	try := []string{"Get started", "You have a key that may use other accounts' devices.", "Try a request", testOrigin + "/v1/models"}
	p.want("none", "open", try, nil)
	list(secret)
	p.want("none", "open", try, nil)

	if r, _ := p.sealedRunTo(secret, "stub-embed", "bob.tv", job, 100); r.status != 200 {
		t.Fatalf("run: %d %s", r.status, r.body)
	}
	p.want("none", "open", []string{"Two ways to use models", "You have no device yet"}, []string{"Get started", "Try a request", "pair the device"})
}

type noSummary struct{ creditLedger }

func (noSummary) CreditSummary(int64, credits.EarnPolicy, time.Time) (store.CreditSummary, error) {
	return store.CreditSummary{}, errors.New("down")
}

func TestOverviewCreditsNotRead(t *testing.T) {
	p := newWaysPage(t)
	p.srv.setLedger(noSummary{p.st})
	p.want("none", "empty", []string{"Your credits could not be read just now."}, []string{"Credits available"})
}

func TestOverviewMarketNotRead(t *testing.T) {
	p := newWaysPage(t)
	if _, err := p.st.DB().Exec(`ALTER TABLE listings RENAME TO listings_away`); err != nil {
		t.Fatal(err)
	}
	p.want("none", "empty", []string{"What is on offer could not be read just now."}, []string{"Nobody else offers"})
}

// Without credits, or on a hub of one's own, the overview is the three steps.
func TestOverviewTwoWaysOnlyHostedWithCredits(t *testing.T) {
	for name, mut := range map[string]func(*config.Config){
		"credits off": func(c *config.Config) { c.Hosted = true },
		"own hub":     func(c *config.Config) { c.Market.Enabled, c.Market.PriceTable = true, true },
	} {
		e := accountEnv(t, func(c *config.Config) {
			c.Accounts.Registration = store.RegistrationOpen
			mut(c)
		})
		b, _ := creditsUser(e, "alice")
		_, body := b.get("/account")
		for _, s := range []string{"Your devices run the models; your keys let apps and scripts use them.", "Three steps from nothing to a working request.", "Add your first device",
			"YOUR_KEY"} {
			if !strings.Contains(body, s) {
				t.Errorf("%s: lacks %q", name, s)
			}
		}
		if strings.Contains(body, "Use the market") || strings.Contains(body, "Use your own devices") {
			t.Errorf("%s: shows two ways", name)
		}
	}
}
