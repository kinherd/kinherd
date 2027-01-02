// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/store"
)

var pairCodeRE = regexp.MustCompile(`class="usercode">([A-Z2-7]{4}-[A-Z2-7]{4})<`)

// pairingCode asks for an account pairing code on /account/devices and returns the code the page shows once.
func pairingCode(t *testing.T, b *acctBrowser, tok string) string {
	t.Helper()
	res, body := b.form("/account/devices/pair", tok, url.Values{})
	m := pairCodeRE.FindStringSubmatch(body)
	if res.StatusCode != 200 || m == nil || !strings.Contains(body, "<svg") || !strings.Contains(body, "Scan QR code") ||
		!strings.Contains(body, "<code>"+testOrigin+"</code>") {
		t.Fatalf("pairing code page: %d %s", res.StatusCode, body)
	}
	return m[1]
}

func redeem(e *env, code, name string) resp {
	return e.do("POST", "/v1/nodes/pair", "", []byte(`{"code":"`+code+`","name":"`+name+`","device":{"manufacturer":"Google","model":"Pixel 8"}}`))
}

func TestAccountPairingCodeOwnsTheNode(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	if !e.cfg.RequireNodeApproval {
		t.Fatal("test expects node approval on (the default)")
	}
	alice, bob := e.acctBrowser(), e.acctBrowser()
	alice.register(newAuthenticator(), "alice", "")
	bob.register(newAuthenticator(), "bob", "")
	users, _ := e.st.Users()
	owners := map[string]int64{}
	for _, u := range users {
		owners[u.Handle] = u.Owner
	}
	tok := alice.csrf("/account/devices")
	if _, page := alice.get("/account/devices"); !strings.Contains(page, "Pair with a QR code") || !strings.Contains(page, `action="/account/devices/pair"`) {
		t.Fatalf("devices page has no QR pairing: %s", page)
	}
	// CSRF and a session are required
	if res, _ := alice.form("/account/devices/pair", "", url.Values{}); res.StatusCode != http.StatusForbidden {
		t.Fatalf("no csrf: %d", res.StatusCode)
	}
	anon := e.acctBrowser()
	atok := anon.csrf("/account/signin")
	if res, _ := anon.form("/account/devices/pair", atok, url.Values{}); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("signed out: %d", res.StatusCode)
	}
	if l, _ := e.st.OwnerLivePairings(owners["alice"]); len(l) != 0 {
		t.Fatalf("refused requests made codes: %+v", l)
	}

	code := pairingCode(t, alice, tok)
	// shown once: the page lists the open code with Cancel, never the code itself
	_, page := alice.get("/account/devices")
	if strings.Contains(page, code) || strings.Contains(page, store.NormCode(code)) || !strings.Contains(page, "Open pairing codes") ||
		!strings.Contains(page, "/cancel") {
		t.Fatalf("devices page after the code: %s", page)
	}
	// bob sees none of alice's codes and cannot cancel them
	btok := bob.csrf("/account/devices")
	if _, bpage := bob.get("/account/devices"); strings.Contains(bpage, "Open pairing codes") {
		t.Fatal("bob's page lists alice's codes")
	}
	live, _ := e.st.OwnerLivePairings(owners["alice"])
	if len(live) != 1 {
		t.Fatalf("alice's codes: %+v", live)
	}
	if res, _ := bob.form("/account/devices/pair/"+strconv.FormatInt(live[0].ID, 10)+"/cancel", btok, url.Values{}); res.StatusCode != http.StatusNotFound {
		t.Fatalf("bob cancelled alice's code: %d", res.StatusCode)
	}

	// the phone redeems it: the node is alice's, under her namespace, and approved by her code
	r := redeem(e, code, "Pixel 8")
	var got struct {
		Name, NodeToken, Hub string
		Pending              bool
	}
	_ = json.Unmarshal(r.body, &got)
	if r.status != 201 || got.Name != "alice.Pixel-8" || got.NodeToken == "" || got.Pending || got.Hub != testOrigin {
		t.Fatalf("redeem: %d %s", r.status, r.body)
	}
	if o, _ := e.st.NodeOwner(got.Name); o != owners["alice"] {
		t.Fatalf("node owner %d, want alice's %d", o, owners["alice"])
	}
	if o, _ := e.st.NodeOwner(got.Name); o == owners["bob"] {
		t.Fatal("alice's code attached a node to bob")
	}
	if r := redeem(e, code, "again"); r.status != http.StatusForbidden {
		t.Fatalf("code reused: %d", r.status)
	}
	if _, page := alice.get("/account/devices"); !strings.Contains(page, "Pixel-8") || strings.Contains(page, "Open pairing codes") {
		t.Fatalf("devices page after pairing: %s", page)
	}

	// an operator code keeps today's behaviour: no owner, pending approval
	op := e.do("POST", "/v1/admin/pairings", adminKey, []byte(`{"name":"tv"}`))
	var pc pairingCreated
	_ = json.Unmarshal(op.body, &pc)
	r = redeem(e, pc.Code, "x")
	_ = json.Unmarshal(r.body, &got)
	if r.status != 201 || got.Name != "tv" || !got.Pending {
		t.Fatalf("operator code: %d %s", r.status, r.body)
	}
	if o, _ := e.st.NodeOwner("tv"); o == owners["alice"] || o == owners["bob"] {
		t.Fatalf("operator code made an account node (owner %d)", o)
	}
}

func TestAccountPairingCodeLimits(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) {
		c.Accounts.Registration = store.RegistrationOpen
		c.Accounts.Defaults.MaxNodes = 1
	})
	alice := e.acctBrowser()
	alice.register(newAuthenticator(), "alice", "")
	tok := alice.csrf("/account/devices")
	var codes []string
	for i := 0; i < accountPairingMaxLive; i++ {
		codes = append(codes, pairingCode(t, alice, tok))
	}
	if res, body := alice.form("/account/devices/pair", tok, url.Values{}); res.StatusCode != http.StatusTooManyRequests ||
		!strings.Contains(body, "open pairing codes") || pairCodeRE.MatchString(body) {
		t.Fatalf("over the live code limit: %d", res.StatusCode)
	}
	users, _ := e.st.Users()
	live, _ := e.st.OwnerLivePairings(users[0].Owner)
	if res, _ := alice.form("/account/devices/pair/"+strconv.FormatInt(live[0].ID, 10)+"/cancel", tok, url.Values{}); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("cancel: %d", res.StatusCode)
	}
	if left, _ := e.st.OwnerLivePairings(users[0].Owner); len(left) != accountPairingMaxLive-1 {
		t.Fatalf("after cancel: %d live", len(left))
	}
	// the device limit (1) holds at redemption: another code cannot add a second device (live[0], the newest, is cancelled)
	if r := redeem(e, codes[1], "one"); r.status != 201 {
		t.Fatalf("first device: %d %s", r.status, r.body)
	}
	if r := redeem(e, codes[0], "two"); r.status != http.StatusForbidden || !strings.Contains(string(r.body), "device limit") ||
		!strings.Contains(string(r.body), `"code":"device_limit"`) {
		t.Fatalf("second device over the limit: %d %s", r.status, r.body)
	}
	// and no new code is made while the account is full
	if res, body := alice.form("/account/devices/pair", tok, url.Values{}); res.StatusCode != http.StatusConflict || !strings.Contains(body, "device limit") {
		t.Fatalf("code while full: %d", res.StatusCode)
	}
}

// On a hosted cell the QR names the public base URL and carries no certificate pin, so the app's "Scan QR code"
// reaches the cell over its public https address with system trust.
func TestAccountPairingCodeHostedPayload(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) {
		h := config.HostedDefaults()
		c.Hosted, c.LAN, c.Market.Enabled, c.Audit = true, h.LAN, false, h.Audit
		c.Nodes.AllowHTTPSNodes = true
		c.Accounts.Registration = store.RegistrationOpen
		c.Pairing.HubCertSha256 = strings.Repeat("ab", 32) // a pin meant for the operator's own codes
	})
	alice := e.acctBrowser()
	alice.register(newAuthenticator(), "alice", "")
	users, _ := e.st.Users()
	pc, err := e.srv.createOwnerPairing(users[0].Owner)
	if err != nil {
		t.Fatal(err)
	}
	var qr map[string]any
	if err := json.Unmarshal([]byte(pc.QR), &qr); err != nil {
		t.Fatal(err)
	}
	if qr["v"] != float64(1) || qr["hub"] != testOrigin || qr["code"] != pc.Code || pc.Hub != testOrigin {
		t.Fatalf("payload %s", pc.QR)
	}
	if _, pinned := qr["hubCertSha256"]; pinned {
		t.Fatalf("account payload carries a certificate pin: %s", pc.QR)
	}
	pubs, _ := qr["publishers"].([]any)
	if len(pubs) != len(e.srv.keys.IDs()) {
		t.Fatalf("publishers %v, want %v", pubs, e.srv.keys.IDs())
	}
	// the page shows the same public address, and the code pairs a node of the account
	pairingCode(t, alice, alice.csrf("/account/devices"))
	r := redeem(e, pc.Code, "phone")
	if r.status != 201 || !strings.Contains(string(r.body), `"hub":"`+testOrigin+`"`) || !strings.Contains(string(r.body), "wss://hub.test/v1/nodes/connect") {
		t.Fatalf("hosted redeem: %d %s", r.status, r.body)
	}
	if o, _ := e.st.NodeOwner("alice.phone"); o != users[0].Owner {
		t.Fatalf("hosted node owner %d", o)
	}
}

// A device request the account approved but the device has not collected yet holds a device slot: a pairing code
// made before it cannot take that slot, and no new code is made while it is held.
func TestAccountPairingCodeCountsApprovedDeviceRequests(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) {
		c.Accounts.Registration = store.RegistrationOpen
		c.Accounts.Defaults.MaxNodes = 1
	})
	alice := e.acctBrowser()
	alice.register(newAuthenticator(), "alice", "")
	tok := alice.csrf("/account/devices")
	code := pairingCode(t, alice, tok)
	r := e.do("POST", "/v1/nodes/pair/device", "", []byte(`{"name":"Attic Pi"}`))
	var d deviceStart
	_ = json.Unmarshal(r.body, &d)
	if res, _ := alice.form("/account/devices", tok, url.Values{"code": {d.UserCode}, "decision": {"approve"}}); r.status != 200 || res.StatusCode != 200 {
		t.Fatalf("approve device request: %d %d", r.status, res.StatusCode)
	}
	if r := redeem(e, code, "phone"); r.status != http.StatusForbidden || !strings.Contains(string(r.body), "device limit") {
		t.Fatalf("code redeemed into a held slot: %d %s", r.status, r.body)
	}
	users, _ := e.st.Users()
	if n, _ := e.st.ActiveKeyCount(users[0].Owner, store.KindNode); n != 0 {
		t.Fatalf("%d node keys", n)
	}
	if res, body := alice.form("/account/devices/pair", tok, url.Values{}); res.StatusCode != http.StatusConflict || !strings.Contains(body, "device limit") {
		t.Fatalf("code made while the slot is held: %d", res.StatusCode)
	}
	// the approved device still collects its key
	if r := poll(e, d); r.status != 200 {
		t.Fatalf("device collects: %d %s", r.status, r.body)
	}
}

// A node paired with an operator code does not take a name inside an account's namespace (as the device flow):
// "bob.pixel" from a device of the operator becomes "bob-pixel", and the node is not bob's.
func TestOperatorPairingCodeStaysOutOfAccountNamespace(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	bob := e.acctBrowser()
	bob.register(newAuthenticator(), "bob", "")
	_, code, err := e.st.CreatePairing(e.cfg.KeyPepper, "", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	r := redeem(e, code, "bob.pixel")
	if r.status != 201 || !strings.Contains(string(r.body), `"name":"bob-pixel"`) {
		t.Fatalf("operator code named into an account: %d %s", r.status, r.body)
	}
	users, _ := e.st.Users()
	if o, _ := e.st.NodeOwner("bob-pixel"); o == users[0].Owner {
		t.Fatalf("the operator's node is owned by bob (%d)", o)
	}
	// a dotted name outside any account's namespace stays as it is
	_, code, _ = e.st.CreatePairing(e.cfg.KeyPepper, "", time.Hour)
	if r := redeem(e, code, "attic.pi"); r.status != 201 || !strings.Contains(string(r.body), `"name":"attic.pi"`) {
		t.Fatalf("operator code, no account namespace: %d %s", r.status, r.body)
	}
}

// A code refused at redemption (the account is full) is not used up: once a device slot is free again the same code
// pairs the device, instead of telling it to ask for a new code.
func TestAccountPairingCodeRefusedIsNotUsedUp(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) {
		c.Accounts.Registration = store.RegistrationOpen
		c.Accounts.Defaults.MaxNodes = 1
	})
	alice := e.acctBrowser()
	alice.register(newAuthenticator(), "alice", "")
	tok := alice.csrf("/account/devices")
	first, second := pairingCode(t, alice, tok), pairingCode(t, alice, tok)
	if r := redeem(e, first, "one"); r.status != 201 {
		t.Fatalf("first device: %d %s", r.status, r.body)
	}
	if r := redeem(e, second, "two"); r.status != http.StatusForbidden || !strings.Contains(string(r.body), `"code":"device_limit"`) {
		t.Fatalf("second device over the limit: %d %s", r.status, r.body)
	}
	keys, _ := e.st.ListKeys(false)
	for _, k := range keys {
		if k.Name == "alice.one" {
			if err := e.srv.revoke(k.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if r := redeem(e, second, "two"); r.status != 201 || !strings.Contains(string(r.body), `"name":"alice.two"`) {
		t.Fatalf("the refused code after a slot was freed: %d %s", r.status, r.body)
	}
	// a code that paired a device stays used
	if r := redeem(e, second, "three"); r.status != http.StatusForbidden || strings.Contains(string(r.body), "device_limit") {
		t.Fatalf("a used code again: %d %s", r.status, r.body)
	}
}

// Devices that collect their key while their account is switched off get none, or one that is off.
func TestDisableRacesThePairing(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) {
		c.Accounts.Registration, c.Pairing.AttemptsPer10Min = store.RegistrationOpen, 1000
	})
	u := e.mkAccount("alice")
	const slots = 50
	if err := e.st.SetAccountLimits(u.Owner, store.Limits{MaxKeys: slots, MaxNodes: slots}); err != nil {
		t.Fatal(err)
	}
	bad, made, refused := 0, 0, 0
	for i := range 300 {
		d, deviceCode, _, err := e.st.CreateDeviceAuth(e.cfg.KeyPepper, "pi", "", "192.0.2.1", time.Hour, 5)
		if err != nil {
			t.Fatal(err)
		}
		if err := e.st.ApproveDeviceAuthFor(d.ID, u.Owner, slots); err != nil {
			t.Fatal(err)
		}
		_, code, err := e.st.CreateOwnerPairing(e.cfg.KeyPepper, "", time.Hour, u.Owner, 1000)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var answers [2]resp
		wg.Go(func() { answers[0] = poll(e, deviceStart{DeviceCode: deviceCode}) })
		wg.Go(func() { answers[1] = redeem(e, code, "tv") })
		time.Sleep(time.Duration(i%50) * 50 * time.Microsecond)
		if _, _, err := e.srv.setAccountEnabled("", u.ID, false); err != nil {
			t.Fatal(err)
		}
		wg.Wait()
		for _, r := range answers {
			switch r.status {
			case 200, 201:
				made++
			case 403:
				refused++
			default:
				t.Errorf("round %d: %d %s", i, r.status, r.body)
			}
		}
		keys, err := e.st.OwnerKeys(u.Owner, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range keys {
			if k.Enabled {
				bad++
			}
			if err := e.srv.revoke(k.ID); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := e.srv.setAccountEnabled("", u.ID, true); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("%d keys made, %d refused", made, refused)
	if bad > 0 {
		t.Errorf("%d keys of a disabled account were on", bad)
	}
}
