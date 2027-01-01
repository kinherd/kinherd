// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/export"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

// sealedOwnerNode connects a node of owner that proves dev as its device key, and waits until the hub has
// recorded the device key. It returns the node key's secret.
func (e *env) sealedOwnerNode(owner int64, name string, dev ed25519.PrivateKey) string {
	e.t.Helper()
	k, tok, err := e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: name, Kind: store.KindNode, Owner: owner})
	if err != nil {
		e.t.Fatal(err)
	}
	job, _ := ecdh.X25519().GenerateKey(nil)
	o := fakenode.Options{HubURL: e.ts.URL, Token: tok, Name: name, JobKey: job, DeviceKey: dev,
		Models: []protocol.Model{{ID: "own-model", Version: "1", Task: "image-embedding", Backend: "stub-cpu", State: "loaded"}}}
	ctx, cancel := context.WithCancel(context.Background())
	e.t.Cleanup(cancel)
	go func() { _ = fakenode.Run(ctx, o) }()
	for i := 0; ; i++ {
		var n int
		_ = e.st.DB().QueryRow(`SELECT COUNT(*) FROM node_device_keys WHERE key_id=?`, k.ID).Scan(&n)
		if n == 1 {
			return tok
		}
		if i > 300 {
			e.t.Fatalf("%s never proved its device key", name)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func deviceFingerprint(dev ed25519.PrivateKey) string {
	sum := sha256.Sum256(dev.Public().(ed25519.PublicKey))
	return hex.EncodeToString(sum[:])
}

func decodeExport(t *testing.T, r resp) *export.File {
	t.Helper()
	if r.status != 200 {
		t.Fatalf("export: %d %s", r.status, r.body)
	}
	f, err := export.Decode(bytes.NewReader(r.body))
	if err != nil {
		t.Fatalf("export does not decode: %v\n%s", err, r.body)
	}
	return f
}

// awaitingPairing names owner's imported devices that have not paired again yet.
func awaitingPairing(t *testing.T, e *env, owner int64) []string {
	t.Helper()
	f, err := e.st.ExportAccount(owner, "", store.ExportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, n := range f.Nodes {
		if n.AwaitingPairing {
			names = append(names, n.Name)
		}
	}
	return names
}

// exportCeremony runs the signed-out export: a passkey assertion, then the one download it grants.
func (b *acctBrowser) exportCeremony(a *authenticator) (int, string) {
	b.t.Helper()
	tok := b.csrf("/account/signin")
	st, opts := b.api("/account/api/export/begin", tok, nil)
	if st != 200 {
		b.t.Fatalf("export begin: %d %v", st, opts)
	}
	st, out := b.api("/account/api/export/finish", tok, a.get(b.t, opts, b.origin))
	if st != 200 {
		return st, ""
	}
	if out["redirect"] != "/account/export" {
		b.t.Fatalf("export finish: %v", out)
	}
	res, body := b.get("/account/export")
	return res.StatusCode, body
}

type hubA struct {
	e          *env
	alice      *authenticator
	aliceOwner int64
	aliceUser  store.User
	keySecret  string
	nodeToken  string
	dev        ed25519.PrivateKey
	codes      []string
	cookie     string
}

// newHubA is a hub with an account that has a key with a team and a budget, a sealed device, a group with a
// member, alert settings with a secret webhook URL, usage and a disabled status.
func newHubA(t *testing.T) *hubA {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	h := &hubA{e: e, alice: newAuthenticator()}
	b := e.acctBrowser()
	h.codes = b.register(h.alice, "alice", "")
	h.cookie = b.cookies[accountCookie]
	e.acctBrowser().register(newAuthenticator(), "bob", "")
	users, _ := e.st.Users()
	h.aliceUser, h.aliceOwner = users[0], users[0].Owner
	if r := e.do("PUT", ownerPath(h.aliceUser, "/limits"), adminKey,
		[]byte(`{"maxKeys":4,"maxNodes":4,"ratePerMin":100,"dailyQuota":5000,"monthlyBytes":1073741824,"maxInFlight":3}`)); r.status != 200 {
		t.Fatalf("limits: %d %s", r.status, r.body)
	}
	tok := b.csrf("/account")
	_, body := b.form("/account/keys", tok, map[string][]string{"name": {"laptop"}})
	h.keySecret = secretRE.FindString(body)
	if h.keySecret == "" {
		t.Fatalf("no key: %s", body)
	}
	name := "home"
	team, err := e.st.CreateTeam(h.aliceOwner, store.TeamInput{Name: &name})
	if err != nil {
		t.Fatal(err)
	}
	keys, _ := e.st.OwnerKeys(h.aliceOwner, false)
	mb, period := credits.Micro(2_000_000), "monthly"
	if _, err := e.st.SetKeyLimits(keys[0].ID, store.KeyLimitsInput{Team: &team.ID, MaxBudget: &mb, BudgetPeriod: &period}); err != nil {
		t.Fatal(err)
	}
	g, err := e.st.CreateGroup(h.aliceOwner, "family")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.InviteToGroup(h.aliceOwner, g.ID, "bob"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.SetAlertConfig(store.AlertConfig{Owner: h.aliceOwner, Thresholds: []int{50, 90}, Format: "json", Enabled: true,
		WebhookURL: "https://hooks.example.com/services/T0/B0/WEBHOOKPATHSECRET?token=WEBHOOKQUERYSECRET"}); err != nil {
		t.Fatal(err)
	}
	_, h.dev, _ = ed25519.GenerateKey(nil)
	h.nodeToken = e.sealedOwnerNode(h.aliceOwner, "alice.tv", h.dev)
	if r := e.do("GET", "/v1/models", h.keySecret, nil); r.status != 200 {
		t.Fatalf("usage: %d", r.status)
	}
	e.st.Flush()
	return h
}

func TestExportImportRoundTrip(t *testing.T) {
	a := newHubA(t)
	e := a.e
	fp := deviceFingerprint(a.dev)

	// The operator disables the account: it can no longer sign in, but it can still export (the free export).
	if r := e.do("POST", ownerPath(a.aliceUser, "/disable"), adminKey, nil); r.status != 200 {
		t.Fatalf("disable: %d", r.status)
	}
	b := e.acctBrowser()
	if st, _ := b.signin(a.alice); st == 200 {
		t.Fatal("a disabled account signed in")
	}
	st, body := e.acctBrowser().exportCeremony(a.alice)
	if st != 200 {
		t.Fatalf("disabled account export: %d %s", st, body)
	}
	f := decodeExport(t, resp{status: 200, body: []byte(body)})
	if f.Account.Handle != "alice" || f.Account.Status != store.UserDisabled || f.Hub != "test-hub" {
		t.Fatalf("account %+v", f.Account)
	}
	if l := f.Account.Limits; l.MonthlyBytes != 1<<30 || l.MaxInFlight != 3 || l.MaxKeys != 4 {
		t.Fatalf("limits %+v", l)
	}
	if len(f.Keys) != 1 || f.Keys[0].Name != "alice.laptop" || f.Keys[0].Team != "home" || f.Keys[0].BudgetPeriod != "monthly" ||
		f.Keys[0].MaxBudget == nil || *f.Keys[0].MaxBudget != 2_000_000 {
		t.Fatalf("keys %+v", f.Keys)
	}
	if len(f.Nodes) != 1 || f.Nodes[0].Name != "alice.tv" || f.Nodes[0].Device == nil || f.Nodes[0].Device.Fingerprint != fp ||
		f.Nodes[0].Device.Alg != "ed25519" { // disabled: its devices are offline, so no live models
		t.Fatalf("nodes %+v", f.Nodes)
	}
	if len(f.Groups) != 1 || len(f.Groups[0].Members) != 1 || f.Groups[0].Members[0].Handle != "bob" {
		t.Fatalf("groups %+v", f.Groups)
	}
	if al := f.Account.Settings.Alerts; al == nil || al.WebhookOrigin != "https://hooks.example.com" || len(al.Thresholds) != 2 {
		t.Fatalf("alerts %+v", al)
	}
	if len(f.Usage) == 0 || len(f.Events) == 0 {
		t.Fatalf("history: %d usage, %d events", len(f.Usage), len(f.Events))
	}
	// the grant works once
	if res, _ := b.get("/account/export"); res.StatusCode == 200 {
		t.Fatal("export without a grant or a session")
	}
	// The operator exports too (admin key only).
	adm := decodeExport(t, e.do("GET", ownerPath(a.aliceUser, "/export"), adminKey, nil))
	if len(adm.Keys) != 1 || len(adm.Nodes) != 1 || adm.Account.Status != store.UserDisabled {
		t.Fatalf("admin export %+v", adm)
	}
	bobKey := e.key("bob.cli", store.KindClient, nil, 0)
	if r := e.do("GET", ownerPath(a.aliceUser, "/export"), bobKey, nil); r.status != http.StatusForbidden {
		t.Fatalf("export with a client key: %d", r.status)
	}
	if r := e.do("GET", ownerPath(a.aliceUser, "/export?history=0"), adminKey, nil); decodeExport(t, r).Usage != nil {
		t.Fatal("history=0 exported usage")
	}

	// Hub B, fresh: import.
	hb := accountEnv(t, nil)
	r := hb.do("POST", "/v1/admin/import?keepLimits=1", adminKey, []byte(body)) // a trusted file (a move): its limits
	if r.status != 201 {
		t.Fatalf("import: %d %s", r.status, r.body)
	}
	var imp struct {
		Account   store.User        `json:"account"`
		Keys      []store.IssuedKey `json:"keys"`
		Enrolment struct {
			Code, Link string
			ExpiresAt  time.Time
		} `json:"enrolment"`
		Nodes int      `json:"nodesAwaitingPairing"`
		Notes []string `json:"notes"`
	}
	if err := json.Unmarshal(r.body, &imp); err != nil {
		t.Fatal(err)
	}
	if imp.Account.Handle != "alice" || imp.Account.Status != store.UserActive || imp.Nodes != 1 || len(imp.Keys) != 1 {
		t.Fatalf("import answer %s", r.body)
	}
	// keys are re-issued: a new secret that works on B, the old one does not
	if imp.Keys[0].Name != "alice.laptop" || imp.Keys[0].Secret == a.keySecret || !strings.HasPrefix(imp.Keys[0].Secret, store.SecretPrefix) {
		t.Fatalf("keys %+v", imp.Keys)
	}
	if r := hb.do("GET", "/v1/models", imp.Keys[0].Secret, nil); r.status != 200 {
		t.Fatalf("re-issued key: %d", r.status)
	}
	if r := hb.do("GET", "/v1/models", a.keySecret, nil); r.status != http.StatusUnauthorized {
		t.Fatalf("hub A's key on hub B: %d", r.status)
	}
	if r := hb.do("GET", "/v1/models", a.nodeToken, nil); r.status != http.StatusUnauthorized {
		t.Fatalf("hub A's node token on hub B: %d", r.status)
	}
	// passkeys absent: the old passkey cannot sign in on B
	if pks, _ := hb.st.Passkeys(imp.Account.ID); len(pks) != 0 {
		t.Fatalf("imported passkeys %v", pks)
	}
	if st, _ := hb.acctBrowser().signin(a.alice); st == 200 {
		t.Fatal("hub A's passkey signed in on hub B")
	}
	if !strings.HasPrefix(imp.Enrolment.Link, testOrigin+"/account/enrol?code=") || time.Until(imp.Enrolment.ExpiresAt) < 23*time.Hour {
		t.Fatalf("enrolment %+v", imp.Enrolment)
	}
	// the enrolment code is stored as a hash only
	var hash string
	_ = hb.st.DB().QueryRow(`SELECT hash FROM account_enrolments`).Scan(&hash)
	if hash == imp.Enrolment.Code || hash != store.TokenHash(imp.Enrolment.Code) {
		t.Fatal("enrolment code not hashed at rest")
	}

	// Enrolment: a new passkey on B, recovery codes, signed in; the code works once.
	nb := hb.acctBrowser()
	if _, page := nb.get("/account/enrol?code=" + imp.Enrolment.Code); !strings.Contains(page, "<strong>alice</strong>") {
		t.Fatalf("enrol page: %s", page)
	}
	ptok := nb.csrf("/account/enrol?code=" + imp.Enrolment.Code)
	fresh := newAuthenticator()
	st, opts := nb.api("/account/api/enrol/begin", ptok, map[string]string{"code": imp.Enrolment.Code})
	if st != 200 {
		t.Fatalf("enrol begin: %d %v", st, opts)
	}
	st, done := nb.api("/account/api/enrol/finish", ptok, fresh.create(t, opts, testOrigin))
	if st != 200 || done["redirect"] != "/account/welcome" {
		t.Fatalf("enrol finish: %d %v", st, done)
	}
	if _, welcome := nb.get("/account/welcome"); len(regexp.MustCompile(`[A-Z2-7]{4}-[A-Z2-7]{4}-[A-Z2-7]{4}-[A-Z2-7]{4}`).FindAllString(welcome, -1)) != store.RecoveryCodes {
		t.Fatal("no recovery codes after enrolment")
	}
	if st, _ := hb.acctBrowser().signin(fresh); st != 200 {
		t.Fatalf("sign in with the enrolled passkey: %d", st)
	}
	again := hb.acctBrowser()
	atok := again.csrf("/account/enrol?code=" + imp.Enrolment.Code)
	if st, _ := again.api("/account/api/enrol/begin", atok, map[string]string{"code": imp.Enrolment.Code}); st != http.StatusForbidden {
		t.Fatalf("enrolment code reused: %d", st)
	}

	// Nodes keep their device fingerprints: B's export shows the device awaiting pairing with the same key.
	fb := decodeExport(t, hb.do("GET", ownerPath(imp.Account, "/export"), adminKey, nil))
	if len(fb.Nodes) != 1 || !fb.Nodes[0].AwaitingPairing || fb.Nodes[0].Device == nil || fb.Nodes[0].Device.Fingerprint != fp ||
		fb.Nodes[0].Device.Short != f.Nodes[0].Device.Short {
		t.Fatalf("hub B nodes %+v", fb.Nodes)
	}
	// The device pairs again on B with its device key: it takes the placeholder's place, same fingerprint.
	hb.sealedOwnerNode(imp.Account.Owner, "alice.tv", a.dev)
	for i := 0; ; i++ {
		if len(awaitingPairing(t, hb, imp.Account.Owner)) == 0 {
			break
		}
		if i > 300 {
			t.Fatal("the re-paired device did not claim its placeholder")
		}
		time.Sleep(10 * time.Millisecond)
	}
	fb = decodeExport(t, hb.do("GET", ownerPath(imp.Account, "/export"), adminKey, nil))
	if len(fb.Nodes) != 1 || fb.Nodes[0].AwaitingPairing || fb.Nodes[0].Device.Fingerprint != fp {
		t.Fatalf("after pairing again %+v", fb.Nodes)
	}
	// bob has no account on B: nothing to invite; the group itself is there, the device share note is given.
	if gs, _ := hb.st.GroupsOf(imp.Account.Owner); len(gs) != 1 || gs[0].Name != "family" || len(gs[0].Members) != 0 {
		t.Fatalf("groups on B %+v", gs)
	}
	if ac, _ := hb.st.AlertConfigOf(imp.Account.Owner); ac.WebhookURL != "" || len(ac.Thresholds) != 2 {
		t.Fatalf("alerts on B %+v", ac)
	}
	if l, _ := hb.st.AccountLimits(imp.Account.Owner); l.MonthlyBytes != 1<<30 || l.MaxInFlight != 3 {
		t.Fatalf("limits on B %+v", l)
	}
}

// The signed-in export needs a fresh passkey confirmation; a deleted account cannot export at all.
func TestAccountExportAuthz(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	alice := newAuthenticator()
	b := e.acctBrowser()
	b.register(alice, "alice", "")
	res, body := b.get("/account/export") // just registered: the sign-in is the proof
	if res.StatusCode != 200 || !strings.Contains(res.Header.Get("Content-Disposition"), "aigw-export-alice-") {
		t.Fatalf("fresh export: %d %s", res.StatusCode, body)
	}
	_, _ = e.st.DB().Exec(`UPDATE account_sessions SET reauth_at=?`, time.Now().Add(-time.Hour).UnixMilli())
	if res, body := b.get("/account/export"); res.StatusCode == 200 || strings.Contains(body, `"format"`) {
		t.Fatalf("stale session exported: %d", res.StatusCode)
	}
	// the export ceremony works signed in too, with the session's CSRF token
	tok := b.csrf("/account/security")
	st, opts := b.api("/account/api/export/begin", tok, nil)
	if st != 200 {
		t.Fatalf("begin: %d", st)
	}
	if st, _ := b.api("/account/api/export/finish", tok, alice.get(t, opts, testOrigin)); st != 200 {
		t.Fatalf("finish: %d", st)
	}
	if res, _ := b.get("/account/export"); res.StatusCode != 200 {
		t.Fatalf("export after the ceremony: %d", res.StatusCode)
	}
	// another account's passkey exports that account, never alice's
	bob := newAuthenticator()
	e.acctBrowser().register(bob, "bob", "")
	if st, body := e.acctBrowser().exportCeremony(bob); st != 200 || !strings.Contains(body, `"handle": "bob"`) || strings.Contains(body, `"handle": "alice"`) {
		t.Fatalf("bob's export: %d", st)
	}
	// deleted: no export, by the account or the operator
	users, _ := e.st.Users()
	if r := e.do("DELETE", ownerPath(users[0], ""), adminKey, []byte(`{"confirm":"alice"}`)); r.status != 200 {
		t.Fatalf("delete: %d %s", r.status, r.body)
	}
	if st, _ := e.acctBrowser().exportCeremony(alice); st == 200 {
		t.Fatal("a deleted account exported")
	}
	if r := e.do("GET", ownerPath(users[0], "/export"), adminKey, nil); r.status != http.StatusNotFound {
		t.Fatalf("admin export of a deleted account: %d", r.status)
	}
	// the operator (owner 1) is not an account
	if r := e.do("GET", "/v1/admin/accounts/1/export", adminKey, nil); r.status != http.StatusNotFound {
		t.Fatalf("operator export: %d", r.status)
	}
}

func TestImportRefusals(t *testing.T) {
	a := newHubA(t)
	file := a.e.do("GET", ownerPath(a.aliceUser, "/export"), adminKey, nil).body
	hb := accountEnv(t, nil)
	post := func(body []byte, key string) resp { return hb.do("POST", "/v1/admin/import", key, body) }
	if r := post(file, a.keySecret); r.status != http.StatusUnauthorized && r.status != http.StatusForbidden {
		t.Fatalf("import without the admin key: %d", r.status)
	}
	if r := hb.do("GET", "/v1/admin/import", adminKey, nil); r.status != http.StatusMethodNotAllowed {
		t.Fatalf("GET import: %d", r.status)
	}
	if r := post(bytes.Replace(file, []byte(`"aigw-export-v1"`), []byte(`"aigw-export-v9"`), 1), adminKey); r.status != 400 || !strings.Contains(string(r.body), "unknown format") {
		t.Fatalf("unknown version: %d %s", r.status, r.body)
	}
	if r := post(bytes.Replace(file, []byte(`"hub": "test-hub"`), []byte(`"hub": "test-hub", "pepper": "x"`), 1), adminKey); r.status != 400 || !strings.Contains(string(r.body), "unknown field") {
		t.Fatalf("unknown field: %d %s", r.status, r.body)
	}
	big := append([]byte(`{"format":"aigw-export-v1","hub":"`), bytes.Repeat([]byte("x"), export.MaxBytes)...)
	if r := post(append(big, `"}`...), adminKey); r.status != http.StatusRequestEntityTooLarge {
		t.Fatalf("too large: %d %s", r.status, r.body)
	}
	// a device whose fingerprint is not its key's: refused, and nothing is created (one transaction)
	var f map[string]any
	_ = json.Unmarshal(file, &f)
	f["nodes"].([]any)[0].(map[string]any)["device"].(map[string]any)["fingerprint"] = strings.Repeat("0", 64)
	bad, _ := json.Marshal(f)
	if r := post(bad, adminKey); r.status != 400 || !strings.Contains(string(r.body), "fingerprint") {
		t.Fatalf("forged fingerprint: %d %s", r.status, r.body)
	}
	if !hb.st.HandleAvailable("alice") {
		t.Fatal("a refused import left the account behind")
	}
	// names from the file stay inside the account's namespace
	_ = json.Unmarshal(file, &f)
	f["keys"].([]any)[0].(map[string]any)["name"] = "bob.stolen"
	f["nodes"].([]any)[0].(map[string]any)["name"] = "admin-tv"
	ns, _ := json.Marshal(f)
	if r := post(ns, adminKey); r.status != 201 {
		t.Fatalf("import: %d %s", r.status, r.body)
	}
	users, _ := hb.st.Users()
	keys, _ := hb.st.OwnerKeys(users[0].Owner, false)
	placeholders := awaitingPairing(t, hb, users[0].Owner)
	if len(keys) != 1 || keys[0].Name != "alice.bob.stolen" || len(placeholders) != 1 || placeholders[0] != "alice.admin-tv" {
		t.Fatalf("names %v %v", keys, placeholders)
	}
	// collision: the handle is now taken, as are reserved names
	if r := post(file, adminKey); r.status != http.StatusConflict {
		t.Fatalf("collision: %d %s", r.status, r.body)
	}
	reserved := bytes.Replace(file, []byte(`"handle": "alice"`), []byte(`"handle": "admin"`), 1)
	if r := post(reserved, adminKey); r.status != http.StatusConflict {
		t.Fatalf("reserved handle: %d %s", r.status, r.body)
	}
	// more client keys than the account's limit
	_ = json.Unmarshal(file, &f)
	f["account"].(map[string]any)["handle"] = "carol"
	f["account"].(map[string]any)["limits"].(map[string]any)["maxKeys"] = 0
	over, _ := json.Marshal(f)
	if r := hb.do("POST", "/v1/admin/import?keepLimits=1", adminKey, over); r.status != 400 || !strings.Contains(string(r.body), "limit") ||
		strings.Contains(string(r.body), "keepLimits") { // already in use: no hint to use it
		t.Fatalf("over the key limit: %d %s", r.status, r.body)
	}
	// accounts off: nothing to import into
	off := newEnv(t, func(c *config.Config) { c.Accounts.Enabled = false })
	if r := off.do("POST", "/v1/admin/import", adminKey, file); r.status != http.StatusForbidden {
		t.Fatalf("accounts off: %d", r.status)
	}
}

// No secret ever leaves in an export: no forbidden field names, and none of the hub's or the account's secret
// values (key and node secrets, their hashes, the admin key, the pepper, ticket keys, passkey credential ids and
// WebAuthn ids, recovery codes, the session cookie, the webhook URL's path and query, the enrolment code).
func TestExportHasNoSecrets(t *testing.T) {
	a := newHubA(t)
	e := a.e
	f := e.do("GET", ownerPath(a.aliceUser, "/export"), adminKey, nil)
	if f.status != 200 {
		t.Fatalf("export: %d", f.status)
	}
	code, _, err := e.st.NewEnrolment(a.aliceUser.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	f2 := e.do("GET", ownerPath(a.aliceUser, "/export"), adminKey, nil).body
	secrets := map[string]string{"key secret": a.keySecret, "node token": a.nodeToken, "admin key": adminKey, "pepper": e.cfg.KeyPepper,
		"key hash": store.Hash(e.cfg.KeyPepper, a.keySecret), "node hash": store.Hash(e.cfg.KeyPepper, a.nodeToken),
		"key prefix": a.keySecret[:len(store.SecretPrefix)+4], "session": a.cookie, "session hash": store.TokenHash(a.cookie),
		"webhook path": "WEBHOOKPATHSECRET", "webhook query": "WEBHOOKQUERYSECRET", "enrolment": code, "enrolment hash": store.TokenHash(code)}
	for i, c := range a.codes {
		secrets["recovery code "+itoa(i)] = c
	}
	tks, _ := e.st.TicketKeys(time.Time{})
	for _, k := range tks {
		secrets["ticket key "+k.KeyID] = base64.StdEncoding.EncodeToString(k.Private.Seed())
		secrets["ticket key hex "+k.KeyID] = hex.EncodeToString(k.Private.Seed())
	}
	for _, enc := range []func([]byte) string{base64.StdEncoding.EncodeToString, base64.RawURLEncoding.EncodeToString, hex.EncodeToString} {
		secrets["credential id"+enc([]byte{1})] = enc(a.alice.credID)
		secrets["webauthn id"+enc([]byte{1})] = enc(a.aliceUser.WebAuthnID)
	}
	if u, err := e.st.User(a.aliceUser.ID); err == nil {
		secrets["webauthn id raw"] = base64.StdEncoding.EncodeToString(u.WebAuthnID)
	}
	for _, body := range [][]byte{f.body, f2} {
		for what, v := range secrets {
			if v != "" && bytes.Contains(body, []byte(v)) {
				t.Errorf("the export contains the %s", what)
			}
		}
		var doc any
		if err := json.Unmarshal(body, &doc); err != nil {
			t.Fatal(err)
		}
		forbidden := regexp.MustCompile(`(?i)secret|hash|prefix|token|password|passkey|credential|recovery|session|pepper|csrf|^ip$|webauthn|seed|private|webhookUrl`)
		var walk func(at string, v any)
		walk = func(at string, v any) {
			switch x := v.(type) {
			case map[string]any:
				for k, c := range x {
					if forbidden.MatchString(k) {
						t.Errorf("forbidden field %s.%s", at, k)
					}
					walk(at+"."+k, c)
				}
			case []any:
				for _, c := range x {
					walk(at+"[]", c)
				}
			}
		}
		walk("file", doc)
	}
}

// An imported account gets this hub's limits for a new account; only keepLimits=1 keeps the file's. On a hosted hub a local-only key stays local-only, with a note.
func TestImportUsesThisHubsLimits(t *testing.T) {
	a := newHubA(t)
	file := a.e.do("GET", ownerPath(a.aliceUser, "/export"), adminKey, nil).body
	var f map[string]any
	_ = json.Unmarshal(file, &f)
	f["account"].(map[string]any)["limits"] = map[string]any{"maxKeys": 1000000000, "maxNodes": 1000000000, "ratePerMin": 0,
		"dailyQuota": 0, "monthlyBytes": 0, "maxInFlight": 0}
	f["keys"].([]any)[0].(map[string]any)["local"] = true
	edited, _ := json.Marshal(f)
	hb := accountEnv(t, nil)
	r := hb.do("POST", "/v1/admin/import", adminKey, edited)
	if r.status != 201 {
		t.Fatalf("import: %d %s", r.status, r.body)
	}
	var imp struct {
		Account store.User `json:"account"`
		Notes   []string   `json:"notes"`
	}
	_ = json.Unmarshal(r.body, &imp)
	d := hb.cfg.Accounts.Defaults
	want := store.Limits{MaxKeys: d.MaxKeys, MaxNodes: d.MaxNodes, RatePerMin: d.RatePerMin, DailyQuota: d.DailyQuota}
	if l, _ := hb.st.AccountLimits(imp.Account.Owner); l != want || l.RatePerMin == 0 {
		t.Fatalf("limits on B %+v, want this hub's defaults %+v", l, want)
	}
	if strings.Contains(strings.Join(imp.Notes, " "), "home network") {
		t.Fatalf("not hosted, but a local-key note: %v", imp.Notes)
	}
	// hosted: the key stays local-only (never widened), and the answer says it cannot be used here
	hosted := accountEnv(t, func(c *config.Config) { c.Hosted = true })
	r = hosted.do("POST", "/v1/admin/import", adminKey, edited)
	if r.status != 201 {
		t.Fatalf("hosted import: %d %s", r.status, r.body)
	}
	_ = json.Unmarshal(r.body, &imp)
	keys, _ := hosted.st.OwnerKeys(imp.Account.Owner, false)
	if len(keys) != 1 || !keys[0].Local || !strings.Contains(strings.Join(imp.Notes, " "), "home network") {
		t.Fatalf("hosted import: keys %+v notes %v", keys, imp.Notes)
	}
}

// An import creates at most MaxGroupsPerAccount groups and sends no more invitations than InviteToGroup would.
func TestImportKeepsGroupAndInviteCaps(t *testing.T) {
	a := newHubA(t)
	file := a.e.do("GET", ownerPath(a.aliceUser, "/export"), adminKey, nil).body
	var f map[string]any
	_ = json.Unmarshal(file, &f)
	var groups []any
	for i := 0; i < 40; i++ {
		groups = append(groups, map[string]any{"name": "g" + strconv.Itoa(i), "members": []any{map[string]any{"handle": "bob"}}})
	}
	f["groups"] = groups
	crafted, _ := json.Marshal(f)
	hb := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	hb.acctBrowser().register(newAuthenticator(), "bob", "")
	r := hb.do("POST", "/v1/admin/import", adminKey, crafted)
	if r.status != 201 {
		t.Fatalf("import: %d %s", r.status, r.body)
	}
	var owned, invites int
	_ = hb.st.DB().QueryRow(`SELECT COUNT(*) FROM groups_ g JOIN users u ON u.owner_id=g.owner_id WHERE u.handle='alice'`).Scan(&owned)
	_ = hb.st.DB().QueryRow(`SELECT COUNT(*) FROM group_members m JOIN users u ON u.owner_id=m.owner_id WHERE u.handle='bob' AND m.status='invited'`).Scan(&invites)
	if owned != store.MaxGroupsPerAccount || invites != store.MaxOpenInvitesFromOne {
		t.Fatalf("alice owns %d groups (cap %d), bob has %d open invitations from her (cap %d)", owned, store.MaxGroupsPerAccount, invites, store.MaxOpenInvitesFromOne)
	}
	if !strings.Contains(string(r.body), "were not imported") || !strings.Contains(string(r.body), "were not sent") {
		t.Fatalf("no notes on what was left out: %s", r.body)
	}
}

// An import invites only active accounts, and nobody who already has MaxOpenInvites open invitations.
func TestImportInvitesWhoCanBeInvited(t *testing.T) {
	a := newHubA(t)
	file := a.e.do("GET", ownerPath(a.aliceUser, "/export"), adminKey, nil).body
	var f map[string]any
	_ = json.Unmarshal(file, &f)
	var members []any
	hb := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	for _, h := range []string{"active", "disabled", "busy"} {
		hb.acctBrowser().register(newAuthenticator(), h, "")
		members = append(members, map[string]any{"handle": h})
	}
	f["groups"] = []any{map[string]any{"name": "g", "members": members}}
	crafted, _ := json.Marshal(f)
	users, _ := hb.st.Users()
	for _, u := range users {
		if u.Handle == "disabled" {
			if r := hb.do("POST", ownerPath(u, "/disable"), adminKey, nil); r.status != 200 {
				t.Fatalf("disable: %d", r.status)
			}
		}
	}
	for i := range store.MaxOpenInvites { // written directly: InviteToGroup takes only MaxOpenInvitesFromOne from one account
		if _, err := hb.st.DB().Exec(`INSERT INTO groups_(id,owner_id,name,created_at) VALUES(?1,?2,?1,0);
			INSERT INTO group_members(group_id,owner_id,status,invited_at) SELECT ?1,owner_id,'invited',0 FROM users WHERE handle='busy'`,
			i+1, store.HomeOwner); err != nil {
			t.Fatal(err)
		}
	}
	r := hb.do("POST", "/v1/admin/import", adminKey, crafted)
	if r.status != 201 || !strings.Contains(string(r.body), "1 group invitation(s) were not sent") {
		t.Fatalf("import: %d %s", r.status, r.body)
	}
	var invited string
	if err := hb.st.DB().QueryRow(`SELECT group_concat(u.handle) FROM group_members m JOIN groups_ g ON g.id=m.group_id
		JOIN users o ON o.owner_id=g.owner_id JOIN users u ON u.owner_id=m.owner_id WHERE o.handle='alice'`).Scan(&invited); err != nil || invited != "active" {
		t.Fatalf("invited %q %v, want only the active account", invited, err)
	}
}

// A refusal for more keys than this hub's limit says how to proceed; a member listed twice is one invitation.
func TestImportKeyLimitHintAndDuplicateMembers(t *testing.T) {
	a := newHubA(t)
	file := a.e.do("GET", ownerPath(a.aliceUser, "/export"), adminKey, nil).body
	tight := accountEnv(t, func(c *config.Config) { c.Accounts.Defaults.MaxKeys = 0 })
	if r := tight.do("POST", "/v1/admin/import", adminKey, file); r.status != 400 || !strings.Contains(string(r.body), "keepLimits=1") {
		t.Fatalf("over this hub's key limit: %d %s", r.status, r.body)
	}
	var f map[string]any
	_ = json.Unmarshal(file, &f)
	f["groups"] = []any{map[string]any{"name": "g", "members": []any{map[string]any{"handle": "bob"}, map[string]any{"handle": "bob"}}}}
	dup, _ := json.Marshal(f)
	hb := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	hb.acctBrowser().register(newAuthenticator(), "bob", "")
	r := hb.do("POST", "/v1/admin/import", adminKey, dup)
	if r.status != 201 || !strings.Contains(string(r.body), "1 group member(s) were invited") {
		t.Fatalf("duplicate member: %d %s", r.status, r.body)
	}
	// over the per-inviter cap (2 open invitations): bob listed twice in the third group is one skipped invitation
	twice := []any{map[string]any{"handle": "bob"}, map[string]any{"handle": "bob"}}
	f["groups"] = []any{map[string]any{"name": "g1", "members": twice}, map[string]any{"name": "g2", "members": twice},
		map[string]any{"name": "g3", "members": twice}}
	f["account"].(map[string]any)["handle"] = "carol"
	capped, _ := json.Marshal(f)
	r = hb.do("POST", "/v1/admin/import", adminKey, capped)
	if r.status != 201 || !strings.Contains(string(r.body), "1 group invitation(s) were not sent") {
		t.Fatalf("duplicate skipped member: %d %s", r.status, r.body)
	}
}

// A group keeps the name its owner gave it, spaces and accents included, through an export and an import.
func TestImportKeepsGroupNames(t *testing.T) {
	a := newHubA(t)
	for _, n := range []string{"My family", "Família", strings.Repeat("x", 64)} {
		if _, err := a.e.st.CreateGroup(a.aliceOwner, n); err != nil {
			t.Fatal(err)
		}
	}
	file := a.e.do("GET", ownerPath(a.aliceUser, "/export"), adminKey, nil).body
	hb := accountEnv(t, nil)
	if r := hb.do("POST", "/v1/admin/import", adminKey, file); r.status != 201 {
		t.Fatalf("import: %d %s", r.status, r.body)
	}
	var names string
	if err := hb.st.DB().QueryRow(`SELECT group_concat(name,'|') FROM (SELECT name FROM groups_ ORDER BY id)`).Scan(&names); err != nil {
		t.Fatal(err)
	}
	if want := "family|My family|Família|" + strings.Repeat("x", 64); names != want {
		t.Fatalf("groups %q, want %q", names, want)
	}
	for _, n := range []string{" ", "<b>", "a\"b", strings.Repeat("x", 65)} {
		if _, err := hb.st.CreateGroup(2, n); err == nil || !strings.Contains(err.Error(), "name:") {
			t.Errorf("a group called %q: %v", n, err)
		}
		var f map[string]any
		_ = json.Unmarshal(file, &f)
		f["account"].(map[string]any)["handle"] = "carol"
		f["groups"] = []any{map[string]any{"name": n}}
		bad, _ := json.Marshal(f)
		if r := hb.do("POST", "/v1/admin/import", adminKey, bad); r.status != 400 || !strings.Contains(string(r.body), "groups[0]") {
			t.Errorf("imported a group called %q: %d %s", n, r.status, r.body)
		}
	}
}
