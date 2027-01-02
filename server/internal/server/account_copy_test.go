// SPDX-License-Identifier: Apache-2.0

package server

import (
	"net/http"
	"net/url"
	"os"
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

func TestBrowserName(t *testing.T) {
	for ua, want := range map[string]string{
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) HeadlessChrome/156.0.0.0 Safari/537.36":           "Chrome on macOS",
		"Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Mobile/15E148 Safari/604.1": "Safari on iPhone",
		"Mozilla/5.0 (X11; Linux x86_64; rv:130.0) Gecko/20100101 Firefox/130.0":                                                                  "Firefox on Linux",
		"": "Unknown browser",
	} {
		if got := browserName(ua); got != want {
			t.Errorf("%q: %q, want %q", ua, got, want)
		}
	}
}

func TestEventText(t *testing.T) {
	for _, c := range [][3]string{
		{"credits-shared", "alice.tv clip-vit-b16", "Shared alice.tv clip-vit-b16"},
		{"credits-price", "alice.tv clip-vit-b16", "Changed the price of alice.tv clip-vit-b16"},
		{"key-limit", "7", "Changed what a key may spend"},
		{"device-approved", "tv from 10.0.0.1", "Approved device tv from 10.0.0.1"},
		{"registered", "policy invite, with an invite", "Account created"},
		{"something-new", "", "Something new"},
	} {
		if got := eventText(c[0], c[1]); got != c[2] {
			t.Errorf("%s: %q, want %q", c[0], got, c[2])
		}
	}
}

func TestPendingWait(t *testing.T) {
	p := credits.EarnPolicy{Pending: 72 * time.Hour, PendingYoung: 14 * 24 * time.Hour, YoungAge: 30 * 24 * time.Hour}
	if got, want := pendingWait(p), "Earnings can be spent after 3 days (14 days while the account is younger than 30 days)."; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	if got := pendingWait(credits.EarnPolicy{}); !strings.Contains(got, "at once") {
		t.Errorf("no wait: %q", got)
	}
}

// A created key redirects to the overview: its secret shows once, and reloading the page does not submit again.
func TestAccountKeyCreatePostRedirectGet(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	alice := e.acctBrowser()
	alice.register(newAuthenticator(), "alice", "")
	tok := alice.csrf("/account")
	res, _ := alice.do(http.MethodPost, "/account/keys", "application/x-www-form-urlencoded",
		strings.NewReader(url.Values{"name": {"laptop"}, "csrf": {tok}}.Encode()), nil)
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/account" {
		t.Fatalf("create: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	_, body := alice.get("/account")
	if !secretRE.MatchString(body) || !strings.Contains(body, "New key: laptop") || !strings.Contains(body, "only on your own devices") {
		t.Fatalf("overview after create: %s", body)
	}
	if _, again := alice.get("/account"); secretRE.MatchString(again) || strings.Contains(again, "already have a key") {
		t.Fatal("a reload shows the secret again or an error")
	}
	if !strings.Contains(body, "<h1>Overview</h1>") || !strings.Contains(body, `class="skip"`) || !strings.Contains(body, `id="main"`) {
		t.Fatal("overview heading or skip link missing")
	}
}

func TestAccountNoticeAfterRevoke(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	alice := e.acctBrowser()
	alice.register(newAuthenticator(), "alice", "")
	tok := alice.csrf("/account")
	alice.form("/account/keys", tok, url.Values{"name": {"laptop"}})
	users, _ := e.st.Users()
	keys, _ := e.st.OwnerKeys(users[0].Owner, false)
	res, _ := alice.form("/account/keys/"+itoa64(keys[0].ID)+"/revoke", tok, url.Values{})
	if loc := res.Header.Get("Location"); res.StatusCode != http.StatusSeeOther || loc != "/account?notice=key-revoked" {
		t.Fatalf("revoke: %d %s", res.StatusCode, loc)
	}
	if _, body := alice.get("/account?notice=key-revoked"); !strings.Contains(body, "Key revoked") {
		t.Fatal("no confirmation")
	}
	if _, body := alice.get("/account?notice=%3Cb%3Ex"); strings.Contains(body, "notice") && strings.Contains(body, "<b>x") {
		t.Fatal("an arbitrary notice was shown")
	}
}

func TestAccountHostedHidesHomeNetworkKeys(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) {
		c.Accounts.Registration = store.RegistrationOpen
		c.Hosted = true
	})
	alice := e.acctBrowser()
	alice.register(newAuthenticator(), "alice", "")
	tok := alice.csrf("/account")
	if _, body := alice.get("/account"); strings.Contains(body, "Only on my home network") {
		t.Fatal("home network switch on a hosted service")
	}
	res, body := alice.form("/account/keys", tok, url.Values{"name": {"homeonly"}, "local": {"1"}})
	if res.StatusCode != http.StatusBadRequest || !strings.Contains(body, "home network") {
		t.Fatalf("local key on hosted: %d", res.StatusCode)
	}
	users, _ := e.st.Users()
	if keys, _ := e.st.OwnerKeys(users[0].Owner, false); len(keys) != 0 {
		t.Fatal("the key was created")
	}
}

func TestAccountSignupURL(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.SignupURL = "https://cloud.example.com/signup" })
	anon := e.acctBrowser()
	for _, p := range []string{"/account/signin", "/account/register"} {
		if _, body := anon.get(p); !strings.Contains(body, `href="https://cloud.example.com/signup"`) {
			t.Errorf("%s lacks the sign-up link: %s", p, body)
		}
	}
	e2 := accountEnv(t, nil)
	if _, body := e2.acctBrowser().get("/account/signin"); strings.Contains(body, "operator") {
		t.Error("sign-in still says operator")
	}
}

func TestAccountFooterLinks(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) {
		c.Accounts.FooterLinks = []config.FooterLink{{Label: "Kinherd Cloud", URL: "https://kinherd.example"}, {Label: "Privacy", URL: "https://kinherd.example/privacy.html"}}
	})
	_, body := e.acctBrowser().get("/account/signin")
	for _, want := range []string{`href="https://kinherd.example">Kinherd Cloud</a>`, `href="https://kinherd.example/privacy.html">Privacy</a>`} {
		if !strings.Contains(body, want) {
			t.Errorf("sign-in page lacks %s", want)
		}
	}
	if _, body := accountEnv(t, nil).acctBrowser().get("/account/signin"); strings.Contains(body, `aria-label="Service"`) {
		t.Error("footer links without config")
	}
}

func TestAccountRegisterFormMatchesServerRule(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	_, body := e.acctBrowser().get("/account/register")
	if strings.Contains(body, "dots") || strings.Contains(body, `\.`) || !strings.Contains(body, `aria-describedby="handle-hint"`) {
		t.Fatalf("register form: %s", body)
	}
}

func TestAccountGroupInvitationBadge(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) {
		c.Accounts.Registration = store.RegistrationOpen
		c.Groups.Enabled = true
	})
	alice, bob := e.acctBrowser(), e.acctBrowser()
	alice.register(newAuthenticator(), "alice", "")
	bob.register(newAuthenticator(), "bob", "")
	users, _ := e.st.Users()
	var aliceOwner int64
	for _, u := range users {
		if u.Handle == "alice" {
			aliceOwner = u.Owner
		}
	}
	g, err := e.st.CreateGroup(aliceOwner, "family")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.InviteToGroup(aliceOwner, g.ID, "bob"); err != nil {
		t.Fatal(err)
	}
	_, body := bob.get("/account")
	if !strings.Contains(body, "1 group invitation waiting") || !strings.Contains(body, "invitation waiting</span>") {
		t.Fatalf("no invitation notice: %s", body[strings.Index(body, "<main"):min(len(body), strings.Index(body, "<main")+900)])
	}
	if _, body := alice.get("/account"); strings.Contains(body, "invitation") {
		t.Fatal("the inviter sees an invitation")
	}
}

func TestAccountSecurityPlainWords(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	alice := e.acctBrowser()
	alice.register(newAuthenticator(), "alice", "")
	_, body := alice.get("/account/security")
	for _, bad := range []string{"aigw-export", "registered: policy", "HeadlessChrome"} {
		if strings.Contains(body, bad) {
			t.Errorf("security page shows %q", bad)
		}
	}
	if !strings.Contains(body, "Account created") {
		t.Error("activity not in plain words")
	}
}

// What the pages and the 412 answer tell somebody to use exists: the Python client and the proxy; the JavaScript
// package does not seal.
func TestAccountSealingAdviceIsTrue(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) {
		c.Accounts.Registration = store.RegistrationOpen
		c.Hosted = true
	})
	alice := e.acctBrowser()
	alice.register(newAuthenticator(), "alice", "")
	_, guide := alice.get("/account")
	_, secret := alice.form("/account/keys", alice.csrf("/account"), url.Values{"name": {"laptop"}})
	r := e.do("POST", "/openai/v1/chat/completions", secretRE.FindString(secret), []byte(`{}`))
	if r.status != http.StatusPreconditionFailed {
		t.Fatalf("plaintext in hosted mode: %d %s", r.status, r.body)
	}
	_, admin := adminDashboard(t, e, "/admin")
	for what, text := range map[string]string{"guide": guide, "new key": secret, "412": string(r.body)} {
		if !strings.Contains(text, "kinherd.sealing") || !strings.Contains(text, "kinherd proxy") {
			t.Errorf("%s: does not say how to seal", what)
		}
	}
	for what, text := range map[string]string{"guide": guide, "new key": secret, "412": string(r.body), "dashboard": admin} {
		if strings.Contains(text, "JavaScript") {
			t.Errorf("%s: names a client that does not exist", what)
		}
	}
	for _, f := range []string{"sdk/python/src/kinherd/sealing.py", "server/cmd/kinherd/proxy.go", "docs/PROXY.md"} {
		if _, err := os.Stat("../../../" + f); err != nil {
			t.Error(err)
		}
	}
}

// A limit of 0 is no cap: the page names only the limits there are.
func TestAccountRequestLimitsText(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	alice := e.acctBrowser()
	alice.register(newAuthenticator(), "alice", "")
	us, _ := e.st.Users()
	for _, c := range []struct {
		rate, day int
		want      string
	}{{60, 1000, "up to 60 per minute and 1000 per day"}, {60, 0, "up to 60 per minute<"}, {0, 1000, "up to 1000 per day"}, {0, 0, ""}} {
		if err := e.st.SetAccountLimits(us[0].Owner, store.Limits{MaxKeys: 5, MaxNodes: 5, RatePerMin: c.rate, DailyQuota: c.day}); err != nil {
			t.Fatal(err)
		}
		_, body := alice.get("/account")
		if !strings.Contains(body, c.want) || (c.want == "" && strings.Contains(body, "keys together")) {
			t.Errorf("%d/min, %d/day: %q is missing", c.rate, c.day, c.want)
		}
	}
}

// The devices page offers the Android app and the Linux installer only when this hub has them.
func TestAccountDevicesDownloads(t *testing.T) {
	e, priv := releaseEnv(t, func(c *config.Config) {
		c.PublicBase = testOrigin
		c.Accounts.Registration = store.RegistrationOpen
	})
	alice := e.acctBrowser()
	alice.register(newAuthenticator(), "alice", "")
	if _, home := alice.get("/account"); !strings.Contains(home, `href="/account/devices#get"`) || strings.Contains(home, "kinherd.dev/download") {
		t.Error("the guide's app link does not lead to the devices page")
	}
	const app, install = `href="/downloads/latest/app-litert2-release.apk"`, "curl -fsSL " + testOrigin + "/install.sh | sh"
	_, body := alice.get("/account/devices")
	if strings.Contains(body, app) || strings.Contains(body, install) || !strings.Contains(body, `id="get"`) || !strings.Contains(body, "no app to download here") {
		t.Error("without a release: offers a download that answers 404")
	}
	if r := e.do("POST", "/v1/admin/releases/node-v0.1.0", adminKey, releaseTar(t, priv, "node-v0.1.0", "0.1.0", false)); r.status != 201 {
		t.Fatalf("upload: %d %s", r.status, r.body)
	}
	if _, body = alice.get("/account/devices"); !strings.Contains(body, app) || !strings.Contains(body, install) {
		t.Error("with a release: no download")
	}
}

// The devices page offers the Mac line, and names a newer version at a Mac that runs an older one, only when this hub's
// release has a node for the Mac. A Linux computer updates itself: nothing is said there.
func TestAccountDevicesMac(t *testing.T) {
	e, priv := releaseEnv(t, func(c *config.Config) {
		c.PublicBase = testOrigin
		c.Accounts.Registration = store.RegistrationOpen
	})
	alice := e.acctBrowser()
	alice.register(newAuthenticator(), "alice", "")
	users, err := e.st.Users()
	if err != nil || len(users) != 1 {
		t.Fatal(users, err)
	}
	for name, d := range map[string]struct{ os, version string }{"old-mac": {"macOS 15.3.1", "0.3.9"}, "new-mac": {"macOS 26.1", "0.4.0"}, "linux": {"Linux 6.8", "0.3.9"}} {
		e.directNode("alice."+name, e.ownerKey("alice."+name, store.KindNode, users[0].Owner), fakenode.Options{Name: "alice." + name, AppVersion: d.version,
			Device: protocol.Device{Manufacturer: "Example", Model: name, OS: d.os}})
	}
	const line, newer, build = "curl -fsSL " + testOrigin + "/install.sh | sh</pre>", "Version 0.4.0 is there. A Mac does not update itself", "Build the node</a>"
	upload := func(name, v string, without ...string) string {
		if r := e.do("POST", "/v1/admin/releases/"+name, adminKey, releaseTar(t, priv, name, v, false, without...)); r.status != 201 {
			t.Fatalf("upload: %d %s", r.status, r.body)
		}
		_, body := alice.get("/account/devices")
		return body
	}
	if body := upload("node-v0.3.9", "0.3.9", macNode); strings.Count(body, line) != 1 || strings.Contains(body, newer) || !strings.Contains(body, build) {
		t.Error("a release without a Mac node: offers one")
	}
	body := upload("node-v0.4.0", "0.4.0")
	if strings.Count(body, line) != 3 || strings.Count(body, newer) != 1 || strings.Contains(body, build) {
		t.Errorf("a release with a Mac node: %d lines, %d newer", strings.Count(body, line), strings.Count(body, newer))
	}
	if old := strings.Index(body, `<div class="name">old-mac`); old < 0 || !strings.Contains(strings.SplitN(body[old:], "</li>", 2)[0], newer) {
		t.Error("the newer version is not named at the Mac that lacks it")
	}
}

// Each button of the app that the devices page names exists in the app.
func TestAccountDevicesNamesRealButtons(t *testing.T) {
	strs, err := os.ReadFile("../../../app/src/main/res/values/strings.xml")
	if err != nil {
		t.Skip("no app sources here")
	}
	page, _ := webFS.ReadFile("web/account/devices.html")
	for _, label := range []string{"Scan QR code", "Show me a code instead"} {
		if !strings.Contains(string(page), label) || !strings.Contains(string(strs), ">"+label+"<") {
			t.Errorf("%q is not on the page or not in the app", label)
		}
	}
	if m := regexp.MustCompile(`app's <em>([^<]+)</em>`).FindAllStringSubmatch(string(page), -1); len(m) != 2 {
		t.Errorf("the page names other buttons: %v", m)
	}
}
