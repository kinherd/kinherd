// SPDX-License-Identifier: Apache-2.0

package server

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/store"
)

// Keys of an account follow its limits up and down when they have none of their own. Keys that an earlier hub made on
// the account page, with a copy of the limits of that day, begin to at the next change; a value an operator chose stays,
// also when it is the same number.
func TestKeysFollowTheAccountsLimits(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) {
		c.Accounts.Registration = store.RegistrationOpen
		c.Accounts.Defaults = config.AccountDefaults{MaxKeys: 20, MaxNodes: 5, RatePerMin: 60, DailyQuota: 1000}
	})
	alice := e.acctBrowser()
	alice.register(newAuthenticator(), "alice", "")
	us, _ := e.st.Users()
	u := us[0]
	_, page := alice.form("/account/keys", alice.csrf("/account"), url.Values{"name": {"new"}})
	secrets := map[string]string{"new": secretRE.FindString(page)}
	// As an earlier hub stored a key from the account page: the limits of the day, and an entry in the account's log.
	old := func(name string, rate, day int) {
		t.Helper()
		_, s, err := e.st.CreateOwnerKey(e.cfg.KeyPepper, store.NewKey{Name: "alice." + name, Owner: u.Owner, RatePerMin: rate, DailyQuota: day}, 20)
		if err != nil {
			t.Fatal(err)
		}
		if err := e.st.LogAccountEvent(u.Owner, "account", "key-created", "", name); err != nil {
			t.Fatal(err)
		}
		secrets[name] = s
	}
	old("old", 60, 1000)
	old("older", 30, 500) // made before an earlier change of the limits
	operator := func(name, limits string) {
		_, secrets[name] = e.adminKeyFor(u.Owner, `{"name":"alice.`+name+`"`+limits+`}`)
	}
	operator("same", `,"ratePerMinute":60,"dailyQuota":1000`)
	operator("small", `,"ratePerMinute":10,"dailyQuota":100`)
	operator("rate", `,"ratePerMinute":10`)
	operator("none", ``)

	// The name of a revoked key from the account page, given again by an operator: the old entry is not this key's.
	_, page = alice.form("/account/keys", alice.csrf("/account"), url.Values{"name": {"again"}})
	if secretRE.FindString(page) == "" {
		t.Fatal("no key named again")
	}
	keys, _ := e.st.ListKeys(false)
	for _, k := range keys {
		if k.Name == "alice.again" {
			if err := e.st.RevokeKey(k.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	time.Sleep(2 * time.Millisecond) // entries and keys are dated to the millisecond
	operator("again", `,"ratePerMinute":10,"dailyQuota":100`)

	type lim struct{ rate, day int }
	check := func(step string, want map[string]lim) {
		t.Helper()
		for name, secret := range secrets {
			p := e.srv.Auth().Authenticate(secret)
			if p == nil {
				t.Fatalf("%s: key %s refused", step, name)
			}
			got := lim{p.RatePerMin, p.DailyQuota}
			if got.rate == 0 { // none of its own: the account's
				got.rate = p.AccountRatePerMin
			}
			if got.day == 0 {
				got.day = p.AccountDailyQuota
			}
			if got != want[name] {
				t.Errorf("%s: key %-5s has %d/min %d/day, want %d/min %d/day", step, name, got.rate, got.day, want[name].rate, want[name].day)
			}
		}
	}
	set := func(rate, day int) {
		t.Helper()
		body := fmt.Sprintf(`{"maxKeys":20,"maxNodes":5,"ratePerMin":%d,"dailyQuota":%d}`, rate, day)
		if r := e.do("PUT", fmt.Sprintf("/v1/admin/accounts/%d/limits", u.Owner), adminKey, []byte(body)); r.status != 200 {
			t.Fatalf("limits: %d %s", r.status, r.body)
		}
	}
	same, small := lim{60, 1000}, lim{10, 100}
	check("before", map[string]lim{"new": {60, 1000}, "none": {60, 1000}, "old": {60, 1000}, "older": {30, 500}, "same": same, "small": small, "again": small, "rate": {10, 1000}})
	for _, c := range []lim{{600, 20000}, {120, 2000}, {600, 20000}, {30, 50}} {
		set(c.rate, c.day)
		check(fmt.Sprintf("%d/min, %d/day", c.rate, c.day), map[string]lim{"new": c, "none": c, "old": c, "older": c, "same": same, "small": small, "again": small, "rate": {10, c.day}})
	}
	set(0, 0) // no cap: the hub's default rate for each key
	all := lim{e.cfg.DefaultRatePerMinute, 0}
	check("no cap", map[string]lim{"new": all, "none": all, "old": all, "older": all, "same": same, "small": small, "again": small, "rate": {10, 0}})
}

// A key of an account whose limits cannot be read is refused, not let in without them.
func TestKeyWithUnreadableAccountLimits(t *testing.T) {
	e := accountEnv(t, nil)
	u := e.mkAccount("alice")
	_, secret := e.adminKeyFor(u.Owner, `{"name":"alice.app"}`)
	_, service := e.adminKeyFor(e.owner("service"), `{"name":"service"}`) // an owner without account limits
	if p := e.srv.Auth().Authenticate(service); p == nil || p.RatePerMin != e.cfg.DefaultRatePerMinute || p.DailyQuota != 0 {
		t.Fatalf("owner without limits: %+v", p)
	}
	if _, err := e.st.DB().Exec(`ALTER TABLE account_limits RENAME TO gone`); err != nil {
		t.Fatal(err)
	}
	e.srv.Auth().Invalidate()
	if p := e.srv.Auth().Authenticate(secret); p != nil {
		t.Errorf("let in with %+v", p)
	}
}

// The dashboard's list of keys says which limits hold: the key's own, its account's, or the hub's.
func TestKeysPageNamesTheLimitThatHolds(t *testing.T) {
	e := accountEnv(t, nil)
	u := e.mkAccount("alice") // 60 a minute, 1000 a day
	e.adminKeyFor(u.Owner, `{"name":"alice.app"}`)
	e.adminKeyFor(u.Owner, `{"name":"alice.small","ratePerMinute":10,"dailyQuota":100}`)
	e.adminKeyFor(u.Owner, `{"name":"alice.tv","kind":"node"}`)
	e.adminKeyFor(e.owner("service"), `{"name":"service"}`)
	b := login(t, e)
	cells := func(page, name string) string {
		t.Helper()
		_, row, ok := strings.Cut(page, "<strong>"+name+"</strong>")
		m := regexp.MustCompile(`<td class="num">([^<]*)</td>\s*<td class="num">([^<]*)</td>`).FindStringSubmatch(row)
		if !ok || m == nil {
			t.Fatalf("no row for %s", name)
		}
		return m[1] + ", " + m[2]
	}
	check := func(want map[string]string) {
		t.Helper()
		_, page, _ := b.get("/admin/keys")
		for name, w := range want {
			if got := cells(page, name); got != w {
				t.Errorf("%s: %s, want %s", name, got, w)
			}
		}
		if !strings.Contains(page, "It follows its account's") {
			t.Error("the page does not explain it")
		}
	}
	check(map[string]string{"alice.app": "account: 60, account: 1000", "alice.small": "10, 100", "alice.tv": "default, ∞", "service": "default, ∞"})
	if err := e.st.SetAccountLimits(u.Owner, store.Limits{MaxKeys: 5, MaxNodes: 5}); err != nil {
		t.Fatal(err)
	}
	check(map[string]string{"alice.app": "default, ∞"})

	home := newEnv(t, nil)
	home.key("app", "client", nil, 0)
	_, page, _ := login(t, home).get("/admin/keys")
	if got := cells(page, "app"); strings.Contains(got, "account") || strings.Contains(page, "its account's") {
		t.Errorf("a hub without accounts: %s", got)
	}
}
