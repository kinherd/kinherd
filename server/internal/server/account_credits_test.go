// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

func TestAccountCreditsPageOffOutsideCreditsMode(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	b, _ := creditsUser(e, "alice")
	tok := b.csrf("/account")
	if res, _ := b.get("/account/credits"); res.StatusCode != http.StatusNotFound {
		t.Fatalf("page: %d", res.StatusCode)
	}
	if res, _ := b.form("/account/credits/share", tok, url.Values{"node": {"alice.tv"}, "model": {"m"}, "on": {"1"}}); res.StatusCode != http.StatusNotFound {
		t.Fatalf("share: %d", res.StatusCode)
	}
	if _, body := b.get("/account"); strings.Contains(body, "/account/credits") || strings.Contains(body, "Credits available") {
		t.Fatal("credits links outside credits mode")
	}
}

func TestAccountCreditsPageShowsOnlyTheOwnersData(t *testing.T) {
	e, led := creditsUIEnv(t, nil)
	alice, aliceOwner := creditsUser(e, "alice")
	_, bobOwner := creditsUser(e, "bob")
	at := time.Now().UTC().Add(-time.Hour)
	next := time.Now().UTC().Add(48 * time.Hour)
	led.sum[aliceOwner] = store.CreditSummary{Available: 18_250_000, Held: 1_000_000, Pending: 850_000, NextAvailableAt: &next,
		EarnedToday: 850_000, EarnCap: 1000_000_000}
	led.sum[bobOwner] = store.CreditSummary{Available: 777_000_000}
	led.entries[aliceOwner] = []store.CreditEntry{
		{ID: 4, Kind: credits.KindEarn, Owner: aliceOwner, Amount: 850_000, Model: "clip-vit-b16", SizeClass: credits.SizeS, Node: "alice.tv",
			LotState: credits.LotPending, AvailableAt: &next, CreatedAt: at, Counterparty: bobOwner},
		{ID: 3, Kind: credits.KindSpend, Owner: aliceOwner, Amount: -4_000_000, Model: "clip-l14-336", SizeClass: credits.SizeM, CreatedAt: at, Counterparty: bobOwner},
		{ID: 2, Kind: credits.KindAdjustment, Owner: aliceOwner, Amount: 2_000_000, Reason: "goodwill", CreatedAt: at},
		{ID: 1, Kind: credits.KindGrant, Owner: aliceOwner, Amount: 20_000_000, Tag: credits.TagWelcome, Memo: "welcome grant", CreatedAt: at},
	}
	led.entries[bobOwner] = []store.CreditEntry{{ID: 9, Kind: credits.KindSpend, Owner: bobOwner, Amount: -1_000_000, Model: "bobs-private-model", CreatedAt: at}}
	led.daily = store.CreditDaily{
		Spend: []store.CreditSpendDay{{Day: "2026-11-22", Model: "clip-l14-336", Requests: 1, Spent: 4_000_000}},
		Earn:  []store.CreditEarnDay{{Day: "2026-11-22", Node: "alice.tv", Model: "clip-vit-b16", Requests: 1, Earned: 850_000}},
	}
	res, body := alice.get("/account/credits")
	if res.StatusCode != 200 {
		t.Fatalf("page: %d %s", res.StatusCode, body)
	}
	for _, want := range []string{"<b>18.25</b>", "<b>0.85</b> credits", "<b>1</b> credits", "Welcome grant", "Earned", "on alice.tv", "Used a shared device",
		"clip-l14-336, size M", "&#43;0.85", "-4", "&#43;20", "goodwill", "available 20", "own devices are always free", "2026-11-22",
		"15% of each payment is a fee. Nobody gets it",
		`aria-current="page">Credits`} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	// random 64-hex tokens (CSRF) contain "777" now and then; drop them before looking for leaks
	scrubbed := regexp.MustCompile(`[0-9a-f]{64}`).ReplaceAllString(body, "")
	for _, leak := range []string{"777", "bobs-private-model", "counterparty", "Counterparty", "private beta"} {
		if strings.Contains(scrubbed, leak) {
			t.Errorf("page leaks %q", leak)
		}
	}
	for _, o := range led.asked {
		if o != aliceOwner {
			t.Fatalf("the page asked the ledger about owner %d", o)
		}
	}
	if !strings.Contains(body, "No prices yet") && !strings.Contains(body, "credits-table") {
		t.Error("no price section")
	}
	// the home page shows the balance line
	if _, home := alice.get("/account"); !strings.Contains(home, "Credits available: <b>18.25</b>") || !strings.Contains(home, `href="/account/credits"`) {
		t.Errorf("home lacks the balance line")
	}
}

func TestAccountCreditsHistoryPaging(t *testing.T) {
	e, led := creditsUIEnv(t, nil)
	b, owner := creditsUser(e, "alice")
	at := time.Now().UTC().Add(-time.Hour)
	for id := int64(120); id >= 1; id-- {
		led.entries[owner] = append(led.entries[owner], store.CreditEntry{ID: id, Kind: credits.KindSpend, Owner: owner, Amount: -1_000_000, Model: "m", CreatedAt: at})
	}
	_, body := b.get("/account/credits")
	if strings.Count(body, "Used a shared device") != 50 || !strings.Contains(body, "/account/credits?before=71") || strings.Contains(body, ">Newest<") {
		t.Fatalf("first page: %d rows", strings.Count(body, "Used a shared device"))
	}
	_, body = b.get("/account/credits?before=71")
	if strings.Count(body, "Used a shared device") != 50 || !strings.Contains(body, "before=21") || !strings.Contains(body, ">Newest<") {
		t.Fatalf("second page: %d rows", strings.Count(body, "Used a shared device"))
	}
	_, body = b.get("/account/credits?before=21")
	if strings.Count(body, "Used a shared device") != 20 || strings.Contains(body, ">Older<") {
		t.Fatalf("last page: %d rows", strings.Count(body, "Used a shared device"))
	}
}

func TestAccountCreditsLedgerDown(t *testing.T) {
	e, led := creditsUIEnv(t, nil)
	b, _ := creditsUser(e, "alice")
	led.err = store.ErrNotBuilt
	res, body := b.get("/account/credits")
	if res.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, "not available right now") {
		t.Fatalf("%d %s", res.StatusCode, body)
	}
}

func TestAccountCreditsShareFlow(t *testing.T) {
	e, _ := creditsUIEnv(t, nil)
	alice, aliceOwner := creditsUser(e, "alice")
	bob, bobOwner := creditsUser(e, "bob")
	e.ownerNode(aliceOwner, "alice.tv", []string{"clip-vit-b16"})
	e.ownerNode(bobOwner, "bob.tv", []string{"clip-vit-b16"})
	tok := alice.csrf("/account/credits")

	// the page lists the device and its model
	_, body := alice.get("/account/credits")
	if !strings.Contains(body, "clip-vit-b16") || strings.Contains(body, "bob.tv") {
		t.Fatalf("devices section: %s", body[strings.Index(body, "Share devices"):])
	}
	// every POST needs the CSRF token
	if res, _ := alice.do("POST", "/account/credits/share", "application/x-www-form-urlencoded",
		strings.NewReader("node=alice.tv&model=clip-vit-b16&on=1"), nil); res.StatusCode != http.StatusForbidden {
		t.Fatalf("share without csrf: %d", res.StatusCode)
	}
	// another account's device is not found
	if res, _ := alice.form("/account/credits/share", tok, url.Values{"node": {"bob.tv"}, "model": {"clip-vit-b16"}, "on": {"0", "1"}}); res.StatusCode != http.StatusNotFound {
		t.Fatalf("sharing bob's device: %d", res.StatusCode)
	}
	if ls, _ := e.st.ListingsForOwner(bobOwner); len(ls) != 0 {
		t.Fatalf("bob's listings changed: %v", ls)
	}
	_ = bob

	priced := false
	if _, ok := e.srv.priceTable(time.Now()); ok {
		priced = true
	}
	res, body := alice.form("/account/credits/share", tok, url.Values{"node": {"alice.tv"}, "model": {"clip-vit-b16"}, "on": {"0", "1"}})
	if !priced {
		// no price table yet: nothing can be shared
		if res.StatusCode != http.StatusBadRequest || !strings.Contains(body, "has no price in this hub") {
			t.Fatalf("share without prices: %d %s", res.StatusCode, body)
		}
		if ls, _ := e.st.ListingsForOwner(aliceOwner); len(ls) != 0 {
			t.Fatalf("listing created without a price: %v", ls)
		}
	} else {
		if res.StatusCode != http.StatusSeeOther {
			t.Fatalf("share: %d %s", res.StatusCode, body)
		}
		ls, _ := e.st.ListingsForOwner(aliceOwner)
		if len(ls) != 1 || ls[0].Visibility != store.VisibilityMarket || !ls[0].Enabled {
			t.Fatalf("listing %v", ls)
		}
		if _, page := alice.get("/account/credits"); !strings.Contains(page, "checked") {
			t.Fatal("switch not on")
		}
	}
	// turning off (hidden 0 only) always works and makes the listing private
	e.list("alice.tv", "clip-vit-b16", 0, store.VisibilityMarket)
	if res, _ := alice.form("/account/credits/share", tok, url.Values{"node": {"alice.tv"}, "model": {"clip-vit-b16"}, "on": {"0"}}); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("unshare: %d", res.StatusCode)
	}
	if ls, _ := e.st.ListingsForOwner(aliceOwner); len(ls) != 1 || ls[0].Visibility != store.VisibilityPrivate {
		t.Fatalf("after unshare %v", ls)
	}
}

func TestAccountCreditsKeyReach(t *testing.T) {
	e, _ := creditsUIEnv(t, nil)
	alice, aliceOwner := creditsUser(e, "alice")
	bob, _ := creditsUser(e, "bob")
	tok := alice.csrf("/account")
	// a new key: the "credits" checkbox decides
	alice.form("/account/keys", tok, url.Values{"name": {"on"}, "credits": {"1"}})
	alice.form("/account/keys", tok, url.Values{"name": {"off"}})
	ks, _ := e.st.OwnerKeys(aliceOwner, false)
	var on, off store.Key
	for _, k := range ks {
		switch k.Name {
		case "alice.on":
			on = k
		case "alice.off":
			off = k
		}
	}
	if on.Reach != store.ReachMarket || off.Reach != store.ReachOwn {
		t.Fatalf("reach on=%q off=%q", on.Reach, off.Reach)
	}
	// opt-in per key: the switch is there, and it starts unchecked
	if _, form := alice.get("/account"); !strings.Contains(form, `name="credits" value="1"`) || strings.Contains(form, `name="credits" value="1" checked`) {
		t.Fatal("the key form's credits switch is missing or checked by default")
	}
	_, page := alice.get("/account/credits")
	if !strings.Contains(page, "alice.on") && !strings.Contains(page, ">on <") {
		t.Fatalf("keys not listed: %s", page)
	}
	// switch the second key on, then back
	if res, _ := alice.form("/account/credits/keys/"+itoa64(off.ID)+"/reach", tok, url.Values{"reach": {"market"}}); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("reach: %d", res.StatusCode)
	}
	if k, _ := e.st.KeyByID(off.ID); k.Reach != store.ReachMarket {
		t.Fatalf("reach %q", k.Reach)
	}
	if res, body := alice.form("/account/credits/keys/"+itoa64(off.ID)+"/reach", tok, url.Values{"reach": {"everyone"}}); res.StatusCode != http.StatusBadRequest || !strings.Contains(body, "Choose whether") {
		t.Fatalf("bad reach: %d", res.StatusCode)
	}
	if res, _ := alice.form("/account/credits/keys/"+itoa64(off.ID)+"/reach", tok, url.Values{"reach": {"own"}}); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("reach back: %d", res.StatusCode)
	}
	if k, _ := e.st.KeyByID(off.ID); k.Reach != store.ReachOwn {
		t.Fatalf("reach %q", k.Reach)
	}
	// another account's key, a device key and a missing id are all not found
	btok := bob.csrf("/account")
	if res, _ := bob.form("/account/credits/keys/"+itoa64(on.ID)+"/reach", btok, url.Values{"reach": {"own"}}); res.StatusCode != http.StatusNotFound {
		t.Fatalf("bob changed alice's key: %d", res.StatusCode)
	}
	if k, _ := e.st.KeyByID(on.ID); k.Reach != store.ReachMarket {
		t.Fatal("alice's key changed")
	}
	e.ownerNode(aliceOwner, "alice.tv", []string{"m"})
	ks, _ = e.st.OwnerKeys(aliceOwner, false)
	for _, k := range ks {
		if k.Kind == store.KindNode {
			if res, _ := alice.form("/account/credits/keys/"+itoa64(k.ID)+"/reach", tok, url.Values{"reach": {"market"}}); res.StatusCode != http.StatusNotFound {
				t.Fatalf("a device key: %d", res.StatusCode)
			}
		}
	}
	if res, _ := alice.form("/account/credits/keys/999999/reach", tok, url.Values{"reach": {"own"}}); res.StatusCode != http.StatusNotFound {
		t.Fatalf("missing key: %d", res.StatusCode)
	}
}

// The share switch and the price table render from canned view data (the price table itself comes from the
// market component; this keeps the markup covered either way).
func TestAccountCreditsTemplateWithPrices(t *testing.T) {
	e, _ := creditsUIEnv(t, nil)
	var sb strings.Builder
	data := map[string]any{"Title": "Credits", "CSRF": strings.Repeat("a", 64), "User": store.User{Handle: "alice"}, "Page": "credits",
		"Brand": "Kinherd", "Credits": true, "Available": "20", "Pending": "0", "Held": "0", "EarnedToday": "0", "EarnCap": "1000", "HasCap": true,
		"FeePercent": "15", "HavePrices": true, "PriceVersion": "v1",
		"Prices": []creditPriceRow{{"clip-vit-b16", creditSizes{"4", "16", "64"}, "none"}},
		"Devices": []creditDevice{{Name: "tv", Full: "alice.tv", Online: true, Models: []creditModel{
			{Model: "clip-vit-b16", Priced: true, Suggested: "4", Shared: true}, {Model: "other", Priced: false}}},
			{Name: "new", Online: true}, {Name: "away"}},
		"Keys": []creditKey{{ID: 7, Name: "laptop", Market: true}}}
	if err := e.srv.acct.pages["credits"].ExecuteTemplate(&sb, "layout.html", data); err != nil {
		t.Fatal(err)
	}
	out := sb.String()
	for _, want := range []string{`name="node" value="alice.tv"`, `name="model" value="clip-vit-b16"`, `value="1" checked data-autosubmit`,
		`name="csrf"`, "No suggested price here yet", "<td>clip-vit-b16</td>", `action="/account/credits/keys/7/reach"`, `name="reach" value="own"`, "15%", "Price list v1",
		`new <span class="badge on">online</span></h3>` + "\n  \n  " + `<p class="muted">No model is ready on this device.`,
		`away <span class="badge">offline</span></h3>` + "\n  \n  " + `<p class="muted">This device has not reported any models yet.`} {
		if !strings.Contains(out, want) {
			t.Errorf("template lacks %q", want)
		}
	}
	// every form on the page carries the CSRF token
	if strings.Count(out, "<form") > strings.Count(out, `name="csrf"`) {
		t.Errorf("a form without csrf: %d forms, %d tokens", strings.Count(out, "<form"), strings.Count(out, `name="csrf"`))
	}
}

// With a pushed price table and the store's ledger: the welcome grant shows on the page, and sharing a priced
// model turns its listing on for the market.
func TestAccountCreditsPricedShareAndBalance(t *testing.T) {
	e, _ := creditsUIEnv(t, func(c *config.Config) { c.Market.MinPrice, c.Market.MaxPrice, c.Market.FeePercent = 1, 100, 15 })
	e.srv.setLedger(e.st)
	if r := e.do("PUT", "/v1/admin/credits/prices", adminKey, []byte(`{"version":"t1","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"welcomeGrant":20,"models":{"clip-vit-b16":4}}`)); r.status != 200 {
		t.Fatalf("push table: %d %s", r.status, r.body)
	}
	alice, aliceOwner := creditsUser(e, "alice")
	e.ownerNode(aliceOwner, "alice.tv", []string{"clip-vit-b16"})
	tok := alice.csrf("/account/credits")
	_, page := alice.get("/account/credits")
	for _, want := range []string{"<b>20</b>", "clip-vit-b16", "Welcome grant"} {
		if !strings.Contains(page, want) {
			t.Fatalf("page lacks %q", want)
		}
	}
	res, body := alice.form("/account/credits/share", tok, url.Values{"node": {"alice.tv"}, "model": {"clip-vit-b16"}, "on": {"0", "1"}})
	if res.StatusCode != http.StatusSeeOther {
		t.Fatalf("share: %d %s", res.StatusCode, body)
	}
	ls, _ := e.st.ListingsForOwner(aliceOwner)
	if len(ls) != 1 || ls[0].Visibility != store.VisibilityMarket || !ls[0].Enabled || ls[0].Price != 0 {
		t.Fatalf("listing %+v", ls)
	}
	if err := e.st.CreditCheck(); err != nil {
		t.Fatal(err)
	}
}

// A node reports its models only while it serves, so a device whose recipe installed a model but that has not
// served yet must still list that model to share, switched off.
func TestAccountCreditsListsRecipeInstalledModels(t *testing.T) {
	e, _ := creditsUIEnv(t, func(c *config.Config) { c.Market.MinPrice, c.Market.MaxPrice, c.Market.FeePercent = 1, 100, 15 })
	e.srv.setLedger(e.st)
	if r := e.do("PUT", "/v1/admin/credits/prices", adminKey, []byte(`{"version":"t1","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"welcomeGrant":20,"models":{"clip-l14-336":10}}`)); r.status != 200 {
		t.Fatalf("push table: %d %s", r.status, r.body)
	}
	alice, aliceOwner := creditsUser(e, "alice")
	e.ownerNode(aliceOwner, "alice.phone", nil) // online; it reports only the fake node's stub model, not clip
	_, page := alice.get("/account/credits")
	const shareField = `name="model" value="clip-l14-336"`
	if strings.Contains(page, shareField) {
		t.Fatal("before any recipe the device must not offer clip-l14-336")
	}
	if err := e.st.AddRecipeStatus(store.RecipeStatus{Recipe: "google-pixel-7-pro", Version: 2, Node: "alice.phone", Owner: aliceOwner, Status: "applied", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	_, page = alice.get("/account/credits")
	if !strings.Contains(page, shareField) {
		t.Fatal("the recipe-installed model is not offered to share")
	}
	if strings.Contains(page, `data-autosubmit`) && strings.Contains(page, `value="1" checked data-autosubmit`) {
		t.Fatal("a recipe-installed model must start unshared")
	}
	if ls, _ := e.st.ListingsForOwner(aliceOwner); len(ls) != 0 {
		t.Fatalf("listing created without the owner's choice: %+v", ls)
	}
	// shared, but the device does not report it (it has not served it yet): the page says nobody can use it now
	tok := alice.csrf("/account/credits")
	if res, _ := alice.form("/account/credits/share", tok, url.Values{"node": {"alice.phone"}, "model": {"clip-l14-336"}, "on": {"0", "1"}}); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("share: %d", res.StatusCode)
	}
	if _, page = alice.get("/account/credits"); !strings.Contains(page, "Shared, not serving now") || strings.Contains(page, ">Shared now<") {
		t.Fatalf("a shared model the device does not report is shown as shared now: %s", page)
	}
}

// The share switch says "Shared now" only for a model the device reports while it serves; a paused device says why.
func TestAccountCreditsShowsNotServing(t *testing.T) {
	e, _ := creditsUIEnv(t, nil)
	render := func(d creditDevice) string {
		var sb strings.Builder
		data := map[string]any{"Title": "Credits", "CSRF": strings.Repeat("a", 64), "User": store.User{Handle: "alice"}, "Page": "credits",
			"Brand": "Kinherd", "Credits": true, "Devices": []creditDevice{d}}
		if err := e.srv.acct.pages["credits"].ExecuteTemplate(&sb, "layout.html", data); err != nil {
			t.Fatal(err)
		}
		return sb.String()
	}
	out := render(creditDevice{Name: "tv", Full: "alice.tv", Online: true, Models: []creditModel{{Model: "clip", Priced: true, Shared: true, Serving: true}}})
	if !strings.Contains(out, ">Shared now<") || strings.Contains(out, "Waiting") {
		t.Fatalf("serving device: %s", out)
	}
	out = render(creditDevice{Name: "phone", Full: "alice.phone", Online: true, Wait: waitingFor(&protocol.Protections{Reason: "on battery; screen on", IdleMinutes: 5}),
		Models: []creditModel{{Model: "clip", Priced: true, Shared: true}}})
	if !strings.Contains(out, "Waiting until it is plugged in and its screen is off for 5 minutes. You can switch a model on for others and set its price now.") || !strings.Contains(out, "Shared, not serving now") {
		t.Fatalf("paused device: %s", out)
	}
	out = render(creditDevice{Name: "phone", Full: "alice.phone", Online: true, Wait: waitingFor(&protocol.Protections{Reason: "on battery"}),
		Models: []creditModel{{Model: "clip", Priced: true, Fixed: true}}})
	if !strings.Contains(out, "You can switch a model on for others now. Others get it") || strings.Contains(out, "set its price") {
		t.Fatalf("paused device with a fixed price: %s", out)
	}
	out = render(creditDevice{Name: "phone", Full: "alice.phone", Online: true, Wait: waitingFor(&protocol.Protections{Reason: "on battery"}),
		Models: []creditModel{{Model: "other"}}})
	if !strings.Contains(out, "Waiting until it is plugged in.</p>") || strings.Contains(out, "You can switch") {
		t.Fatalf("paused device whose model has no price: %s", out)
	}
	for _, fixed := range []bool{false, true} {
		out = render(creditDevice{Name: "pc", Full: "alice.pc", Online: true, Wait: waitingFor(&protocol.Protections{Reason: "on battery"}),
			Models: []creditModel{{Model: "clip", Priced: true, Fixed: fixed, NotOffered: "Not offered for credits: because."}}})
		if !strings.Contains(out, "Waiting until it is plugged in.</p>") || strings.Contains(out, "You can switch") || !strings.Contains(out, "Not offered for credits: because.") {
			t.Fatalf("paused device whose model is not for others: %s", out)
		}
	}
	out = render(creditDevice{Name: "pc", Full: "alice.pc", Online: true, Wait: waitingFor(&protocol.Protections{Reason: "on battery"})}) // an older node
	if !strings.Contains(out, "Waiting until it is plugged in.</p>") || strings.Contains(out, "has not reported any models") || strings.Contains(out, "No model is ready") {
		t.Fatalf("paused device that lists no model: %s", out)
	}
}

// A chat model can be switched on for others only when it is a signed package of this hub, as shareable decides.
func TestAccountCreditsSwitchOfChatModels(t *testing.T) {
	priv, trust := publisher(t)
	e, _ := creditsUIEnv(t, func(c *config.Config) {
		trust(c)
		c.Market.MinPrice, c.Market.MaxPrice = 1, 100
	})
	e.srv.setLedger(e.st)
	e.pushTable(`{"version":"t1","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"models":{"signed":1,"local":1,"old":1,"other":1,"missing":1,"stub-embed":1}}`)
	files := chatPkgFiles(t, priv, "signed", "1")
	for _, f := range []map[string][]byte{files, chatPkgFiles(t, priv, "other", "1")} {
		if r := e.do("POST", "/v1/admin/packages", adminKey, tarBytes(f), "Content-Type", "application/x-tar"); r.status != 201 {
			t.Fatalf("upload: %d %s", r.status, r.body)
		}
	}
	var models []protocol.Model
	for _, id := range []string{"signed", "local", "old", "other", "missing"} {
		m := fakenode.ChatModel(id)
		if id != "old" {
			m.ManifestSHA256 = manifestSum(files)
		}
		m.Local = id == "local"
		models = append(models, m)
	}
	alice, owner := creditsUser(e, "alice")
	e.chatNode(owner, "alice.pc", fakenode.Options{Models: append(models, fakenode.DefaultModels()[0])}) // a picture model has a switch and no such words
	_, page := alice.get("/account/credits")
	for _, m := range models {
		if got := strings.Contains(page, `aria-label="Share `+m.ID+` on pc"`); got != (m.ID == "signed") || got != e.srv.shareable(m) {
			t.Errorf("%s: switch %v, shareable %v", m.ID, got, e.srv.shareable(m))
		}
	}
	if n := strings.Count(page, "Only you can use this model."); n != 4 {
		t.Errorf("%d models only for their owner, want 4", n)
	}
	const length, whose = "The price is for one message and one answer of at most 400 tokens.", "This device then writes text for people you do not know. You do not see who they are, and they do not see your name."
	lacks(t, "signed", text(blockOf(t, page, shareBlock(keyIDOf(t, e, "alice.pc"), "signed"))), length, whose)
	if n := strings.Count(page, length); n != 1 {
		t.Errorf("%d models say what a chat costs, want 1", n)
	}
	lacks(t, "the price list", text(page), "A chat model on somebody else's device gives one answer for this price, of at most 400 tokens.")
}

// While a computer waits or its chat model loads, the node calls every chat model local. The page then goes by the hub's
// package, so a signed one can be switched on, and by what the device says once the model is loaded.
func TestChatModelThatIsNotLoaded(t *testing.T) {
	priv, trust := publisher(t)
	e, _ := creditsUIEnv(t, func(c *config.Config) {
		trust(c)
		c.Market.MinPrice, c.Market.MaxPrice = 1, 100
	})
	e.srv.setLedger(e.st)
	e.pushTable(`{"version":"t1","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"models":{"signed":1,"mine":1,"bare":1}}`)
	for _, id := range []string{"signed", "bare"} {
		if r := e.do("POST", "/v1/admin/packages", adminKey, tarBytes(chatPkgFiles(t, priv, id, "1")), "Content-Type", "application/x-tar"); r.status != 201 {
			t.Fatalf("upload: %d %s", r.status, r.body)
		}
	}
	alice, owner := creditsUser(e, "alice")
	model := func(id, state string) protocol.Model {
		m := fakenode.ChatModel(id)
		m.Local, m.State = true, state
		return m
	}
	linux := protocol.Device{Manufacturer: "Example", Model: "PC", OS: "Linux 6.1 (Debian)", RAMMB: 8192, Accelerators: []string{"cpu"}}
	_, tok, err := e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: "alice.pc", Kind: store.KindNode, Owner: owner})
	if err != nil {
		t.Fatal(err)
	}
	e.directNode("alice.pc", tok, fakenode.Options{Name: "alice.pc", Device: linux, Protections: &protocol.Protections{Reason: "on battery"},
		Models: []protocol.Model{model("signed", "unloaded"), model("mine", "unloaded"), model("bare", "loaded")}})
	const later = "It is not loaded now. Once it is, this page says whether others can get it."
	_, page := alice.get("/account/credits")
	for id, open := range map[string]bool{"signed": true, "mine": false, "bare": false} { // bare: loaded, but without its sandbox
		got := blockOf(t, page, shareBlock(keyIDOf(t, e, "alice.pc"), id))
		if strings.Contains(got, `role="switch"`) != open || strings.Contains(got, later) != open || strings.Contains(got, onlyYou) == open || strings.Contains(got, "Not offered for credits") {
			t.Errorf("%s: %s", id, text(got))
		}
		r := e.do("PUT", "/v1/listings", adminKey, fmt.Appendf(nil, `{"node":"alice.pc","model":%q,"visibility":"market"}`, id))
		if (r.status == 200) != open || !open && !strings.Contains(string(r.body), onlyYou) {
			t.Errorf("switching %s on: %d %s", id, r.status, r.body)
		}
	}
	var list struct {
		Listings []struct {
			Model, NotOffered string
			OwnerOnly         bool
		}
	}
	r := e.do("GET", fmt.Sprintf("/v1/listings?owner=%d", owner), adminKey, nil)
	_ = json.Unmarshal(r.body, &list)
	if len(list.Listings) != 3 {
		t.Fatalf("listings: %s", r.body)
	}
	for _, l := range list.Listings {
		if l.OwnerOnly != (l.Model != "signed") || (l.NotOffered != "") != l.OwnerOnly {
			t.Errorf("listing %+v", l)
		}
	}
	if e.srv.shareable(model("signed", "unloaded")) {
		t.Error("a model that is not loaded takes other people's jobs")
	}
}

// A paused node's reason reaches the share page; its reported models are not "Shared now".
func TestAccountCreditsPausedDevice(t *testing.T) {
	e, _ := creditsUIEnv(t, nil)
	_, owner := creditsUser(e, "alice")
	_, tok, err := e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: "alice.phone", Kind: store.KindNode, Owner: owner})
	if err != nil {
		t.Fatal(err)
	}
	e.directNode("alice.phone", tok, fakenode.Options{Name: "alice.phone",
		Protections: &protocol.Protections{RequireCharging: true, Serving: false, Reason: "on battery"}})
	u, _ := e.st.UserByOwner(owner)
	devs, _, _ := e.srv.acct.creditsDevices(u, credits.PriceTable{}, false)
	if len(devs) != 1 || devs[0].Wait == nil || devs[0].Wait.For != " until it is plugged in" || len(devs[0].Models) == 0 || devs[0].Models[0].Serving {
		t.Fatalf("paused device: %+v", devs)
	}
}
