// SPDX-License-Identifier: Apache-2.0

package server

import (
	"fmt"
	"net/http"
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

// creditsPageEnv is a hub with accounts, groups and the store's ledger: alice buys from bob, whose device is bob.tv.
func creditsPageEnv(t *testing.T, groups bool) (e *env, alice, bob *acctBrowser, buyer, seller, node int64) {
	t.Helper()
	e, _ = creditsUIEnv(t, func(c *config.Config) {
		c.Market.MinPrice, c.Market.MaxPrice, c.Market.FeePercent = 1, 100, 15
		c.Groups.Enabled = groups
	})
	installMarketLedger(e)
	e.pushTable(`{"version":"t1","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"welcomeGrant":50,"models":{"stub-embed":1,"clip":2}}`)
	alice, buyer = creditsUser(e, "alice")
	bob, seller = creditsUser(e, "bob")
	_, node = e.sealedNode(seller, "bob.tv", fakenode.Options{Models: append(fakenode.DefaultModels(), protocol.Model{ID: "clip", Version: "1", Task: "image-embedding", State: "loaded"})})
	return e, alice, bob, buyer, seller, node
}

// Both people of a use find the report at their line of the history, with the reasons of their side.
func TestAccountCreditsReport(t *testing.T) {
	e, alice, bob, buyer, seller, node := creditsPageEnv(t, false)
	entry := map[string]int64{}
	for _, x := range e.creditHold("r:1:use-0001", buyer, seller, node, credits.Unit, credits.EarnPolicy{}).Entries {
		entry[x.Kind] = x.ID
	}
	const path = "/account/credits/report"
	dora, _ := creditsUser(e, "dora")
	for _, c := range []struct {
		b           *acctBrowser
		side, kind  string
		reason, say string
	}{{alice, "buyer", credits.KindSpend, "wrong", "You reported: The answer is wrong"}, {bob, "seller", credits.KindEarn, "attack", "You reported: It tried to harm or overload my device"}} {
		id := itoa64(entry[c.kind])
		_, page := c.b.get("/account/credits")
		if n := strings.Count(page, `<details class="report">`); n != 1 {
			t.Errorf("%s: %d lines to report, want the use and not the welcome grant", c.side, n)
		}
		for side, rs := range credits.ReportReasons {
			for _, r := range rs {
				if strings.Contains(page, `<option value="`+r.Code+`">`+r.Text+`</option>`) != (side == c.side) {
					t.Errorf("%s: wrong about the reason %s", c.side, r.Code)
				}
			}
		}
		if !strings.Contains(page, "You can report it for 90 days, and an operator looks at it. A report only informs: it gives no credits back, stops nobody, and the other person does not see it.") || strings.Contains(page, "You reported") {
			t.Errorf("%s: the page before the report", c.side)
		}
		tok := c.b.csrf("/account/credits")
		dtok := dora.csrf("/account/credits")
		for _, entry := range []string{id, "999999", "x", ""} {
			if res, body := dora.form(path, dtok, url.Values{"entry": {entry}, "reason": {c.reason}}); res.StatusCode != http.StatusNotFound || body != "404 page not found\n" {
				t.Errorf("%s: a stranger with the entry %q: %d %s", c.side, entry, res.StatusCode, body)
			}
		}
		if res, body := c.b.form(path, tok, url.Values{"entry": {id}}); res.StatusCode != http.StatusBadRequest || !strings.Contains(body, "Choose what was wrong, then send the report.") {
			t.Errorf("%s without a reason: %d", c.side, res.StatusCode)
		}
		res, _ := c.b.form(path+"?before=900", tok, url.Values{"entry": {id}, "reason": {c.reason}})
		if loc := res.Header.Get("Location"); res.StatusCode != http.StatusSeeOther || loc != "/account/credits?before=900#use-"+id {
			t.Errorf("%s: %d to %q", c.side, res.StatusCode, loc)
		}
		_, page = c.b.get("/account/credits?before=900")
		if !strings.Contains(page, c.say) || strings.Contains(page, `<details class="report">`) || !strings.Contains(page, `<li id="use-`+id+`">`) {
			t.Errorf("%s: the page after the report lacks %q or still offers it", c.side, c.say)
		}
		c.b.form(path, tok, url.Values{"entry": {id}, "reason": {c.reason}})
		if _, page := c.b.get("/account/security"); strings.Count(page, "Reported a use") != 1 {
			t.Errorf("%s: the list of activity does not have the report once", c.side)
		}
	}
	if evs := e.creditEvents(credits.EventReported); len(evs) != 2 {
		t.Errorf("%d events, want one for each report", len(evs))
	}

	// A line on an older page keeps the page; one too many is refused with a page that says when.
	var last int64
	for i := range credits.ReportsPerDay + creditsPageSize {
		for _, x := range e.creditHold(fmt.Sprintf("r:1:many-%04d", i), buyer, seller, node, credits.Unit/10, credits.EarnPolicy{}).Entries {
			if x.Kind == credits.KindSpend {
				last = x.ID
			}
		}
		if i < credits.ReportsPerDay-1 {
			if _, _, err := e.st.ReportUse(buyer, last, "wrong", time.Now()); err != nil {
				t.Fatal(err)
			}
		}
	}
	res, body := alice.form(path, alice.csrf("/account/credits"), url.Values{"entry": {itoa64(last)}, "reason": {"wrong"}})
	if res.StatusCode != http.StatusTooManyRequests || res.Header.Get("Retry-After") == "" || !strings.Contains(body, "You have sent 20 reports today, and no more are possible. Report this use tomorrow.") {
		t.Errorf("over the limit: %d", res.StatusCode)
	}
	_, older := alice.get("/account/credits?before=" + itoa64(last-100))
	if !strings.Contains(older, `action="/account/credits/report?before=`+itoa64(last-100)+`"`) {
		t.Error("the report on an older page does not come back to it")
	}

	// 90 days later the hub has forgotten who the other one was: nothing is left to report.
	if _, _, err := e.st.PruneCreditDetail(pairDetailDays, time.Now().AddDate(0, 0, pairDetailDays+1)); err != nil {
		t.Fatal(err)
	}
	if _, page := alice.get("/account/credits"); strings.Contains(page, `<details class="report">`) || strings.Contains(page, "You reported") {
		t.Error("a use whose other account is forgotten can be reported")
	}
}

// One button ends every offer of the account to strangers, and the page names them.
func TestAccountCreditsStopAll(t *testing.T) {
	for _, groups := range []bool{false, true} {
		t.Run(fmt.Sprint("groups ", groups), func(t *testing.T) {
			e, alice, bob, _, seller, node := creditsPageEnv(t, groups)
			const path, button = "/account/credits/stop", "Stop offering all my devices"
			shown := func(page string) bool { return !strings.Contains(page, `<div id="stop-all" hidden>`) }
			if _, page := bob.get("/account/credits"); shown(page) || !strings.Contains(page, button) {
				t.Error("the button shows before anything is offered")
			}
			e.sealedNode(seller, "bob.phone", fakenode.Options{})
			e.share("bob.tv", "stub-embed")
			e.share("bob.phone", "stub-embed")
			e.list("bob.tv", "clip", 3*credits.Unit, store.VisibilityMarket)
			if groups {
				g, err := e.st.CreateGroup(seller, "Family")
				if err != nil {
					t.Fatal(err)
				}
				if err := e.st.ShareNode(seller, g.ID, node, []string{"*"}); err != nil {
					t.Fatal(err)
				}
			}
			_, page := bob.get("/account/credits")
			if !shown(page) || strings.Contains(page, "Switched off:") || strings.Contains(page, "Groups are not included") != groups ||
				!strings.Contains(page, "Stop offering every model on every device to strangers?") {
				t.Error("the page before")
			}
			alice.form(path, alice.csrf("/account/credits"), url.Values{})
			if ls, _ := e.st.ListingsForOwner(seller); len(ls) != 3 || ls[0].Visibility != store.VisibilityMarket {
				t.Fatalf("another account ended them: %+v", ls)
			}
			res, _ := bob.form(path, bob.csrf("/account/credits"), url.Values{})
			loc := res.Header.Get("Location")
			if res.StatusCode != http.StatusSeeOther || !strings.HasPrefix(loc, "/account/credits?stopped=") {
				t.Fatalf("stop: %d to %q", res.StatusCode, loc)
			}
			_, page = bob.get(loc)
			if shown(page) || strings.Contains(page, `value="1" checked data-autosubmit`) || strings.Contains(page, "stay shared there") != groups ||
				!strings.Contains(page, "You can use your devices as before, and your prices are kept.") {
				t.Error("the page afterwards")
			}
			for _, what := range []string{"Switched off: ", "stub-embed on tv", "clip on tv", "stub-embed on phone"} {
				if !strings.Contains(page, what) {
					t.Errorf("the page afterwards lacks %q", what)
				}
			}
			if ls, err := e.st.ListingsForModel("clip"); err != nil || len(ls) != 1 || ls[0].Price != 3*credits.Unit || !ls[0].Enabled || ls[0].Visibility != store.VisibilityPrivate {
				t.Errorf("the listing afterwards: %+v %v", ls, err)
			}
			if groups {
				if shares, err := e.st.DB().Query(`SELECT 1 FROM group_shares`); err != nil || !shares.Next() {
					t.Errorf("the share in the group is gone: %v", err)
				} else {
					shares.Close()
				}
			}
			for _, q := range []string{"1", "x"} {
				if _, page := bob.get("/account/credits?stopped=" + q); strings.Contains(page, "Switched off:") {
					t.Errorf("stopped=%q says that something was switched off", q)
				}
			}
			if _, page := bob.get("/account/security"); strings.Count(page, "Stopped offering all devices") != 1 {
				t.Error("the list of activity does not have it once")
			}
			const nothing = "Nothing is offered to strangers now."
			if _, page := bob.get("/account/credits"); strings.Contains(page, nothing) {
				t.Error("the page says so without the button")
			}
			res, _ = bob.form(path, bob.csrf("/account/credits"), url.Values{}) // tapped twice
			_, page = bob.get(res.Header.Get("Location"))
			if !strings.Contains(page, nothing) || strings.Contains(page, "Switched off:") || strings.Contains(page, "stay shared there") != groups {
				t.Error("the page after a second time")
			}
			if _, page := bob.get("/account/security"); strings.Count(page, "Stopped offering all devices") != 1 {
				t.Error("a second time is in the list of activity")
			}
			e.share("bob.tv", "stub-embed")
			if _, page := bob.get(res.Header.Get("Location")); strings.Contains(page, nothing) {
				t.Error("the page says that nothing is offered, and something is")
			}
			for range 120 {
				bob.form("/account/credits/share", bob.csrf("/account/security"), url.Values{})
			}
			if res, _ := bob.form("/account/credits/share", bob.csrf("/account/security"), url.Values{}); res.StatusCode != http.StatusTooManyRequests {
				t.Fatalf("after 120 changes: %d", res.StatusCode)
			}
			if res, _ := bob.form(path, bob.csrf("/account/credits"), url.Values{}); res.StatusCode != http.StatusSeeOther {
				t.Errorf("the button after 120 changes: %d", res.StatusCode)
			}
		})
	}
}

// Beside the switches stand three facts, each from the setting that decides it.
func TestAccountCreditsFacts(t *testing.T) {
	for fee, want := range map[float64]string{15: "15% is taken out of each payment. Nobody gets it.", 0: "Nothing is taken out of a payment."} {
		e, _ := creditsUIEnv(t, func(c *config.Config) { c.Market.FeePercent = fee })
		b, _ := creditsUser(e, "alice")
		_, page := b.get("/account/credits")
		for _, want := range []string{"<li>People on the same network as your device cannot use it for credits.</li>",
			"<li>" + pendingWait(e.srv.earnPolicy()) + "</li>", "<li>" + want + "</li>"} {
			if !strings.Contains(page, want) {
				t.Errorf("fee %v: the page lacks %q", fee, want)
			}
		}
	}
}
