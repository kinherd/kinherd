// SPDX-License-Identifier: Apache-2.0

package server

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/store"
)

// mkAccount creates account handle directly in the store and returns it.
func (e *env) mkAccount(handle string) store.User {
	e.t.Helper()
	u, _, err := e.st.CreateAccount(store.NewAccount{Handle: handle, WebAuthnID: []byte("wid-" + handle),
		Passkey: store.Passkey{CredentialID: []byte("cred-" + handle), Data: []byte("{}")},
		Limits:  store.Limits{MaxKeys: 5, MaxNodes: 5, RatePerMin: 60, DailyQuota: 1000}})
	if err != nil {
		e.t.Fatal(err)
	}
	return u
}

func ownerPath(u store.User, rest string) string {
	return "/v1/admin/accounts/" + itoa64(u.Owner) + rest
}

func TestAdminAccountsAPIAuthAndMethods(t *testing.T) {
	e := accountEnv(t, nil)
	alice := e.mkAccount("alice")
	client := e.key("c", store.KindClient, nil, 0)
	routes := []struct {
		method, path, allow string
	}{
		{"GET", "/v1/admin/accounts", "GET"},
		{"GET", "/v1/admin/accounts/policy", "GET, PUT"},
		{"PUT", "/v1/admin/accounts/policy", "GET, PUT"},
		{"GET", "/v1/admin/accounts/invites", "GET, POST"},
		{"POST", "/v1/admin/accounts/invites", "GET, POST"},
		{"DELETE", "/v1/admin/accounts/invites/1", "DELETE"},
		{"PUT", ownerPath(alice, "/limits"), "PUT"},
		{"POST", ownerPath(alice, "/disable"), "POST"},
		{"POST", ownerPath(alice, "/enable"), "POST"},
		{"DELETE", ownerPath(alice, ""), "DELETE"},
	}
	for _, rt := range routes {
		t.Run(rt.method+" "+rt.path, func(t *testing.T) {
			if r := e.do(rt.method, rt.path, "", []byte(`{}`)); r.status != http.StatusUnauthorized {
				t.Fatalf("no key: %d", r.status)
			}
			if r := e.do(rt.method, rt.path, client, []byte(`{}`)); r.status != http.StatusForbidden || errCode(t, r) != "forbidden" {
				t.Fatalf("client key: %d %s", r.status, r.body)
			}
			if r := e.do(rt.method, rt.path, "sk-aigw-not-a-real-key-0000000000", []byte(`{}`)); r.status != http.StatusUnauthorized {
				t.Fatalf("bad key: %d", r.status)
			}
			wrong := "PATCH"
			r := e.do(wrong, rt.path, adminKey, []byte(`{}`))
			if r.status != http.StatusMethodNotAllowed || r.header.Get("Allow") != rt.allow || errCode(t, r) != "method_not_allowed" {
				t.Fatalf("wrong method: %d allow=%q %s", r.status, r.header.Get("Allow"), r.body)
			}
		})
	}
	// nothing changed on the way
	if u, _ := e.st.User(alice.ID); u.Status != store.UserActive {
		t.Fatal("refused requests changed the account")
	}
	ev, _ := e.st.AccountEvents(0, 50)
	for _, x := range ev {
		if x.Actor == "admin" {
			t.Fatalf("refused request wrote an event: %+v", x)
		}
	}
}

func TestAdminAccountsAPIBadInput(t *testing.T) {
	e := accountEnv(t, nil)
	alice := e.mkAccount("alice")
	big := `{"note":"` + strings.Repeat("x", 5000) + `"}`
	cases := []struct {
		name, method, path, body string
		status                   int
	}{
		{"policy unknown field", "PUT", "/v1/admin/accounts/policy", `{"registration":"open","colour":"x"}`, 400},
		{"policy bad value", "PUT", "/v1/admin/accounts/policy", `{"registration":"public"}`, 400},
		{"policy empty", "PUT", "/v1/admin/accounts/policy", `{}`, 400},
		{"policy cap too big", "PUT", "/v1/admin/accounts/policy", `{"maxAccounts":100001}`, 400},
		{"policy cap negative", "PUT", "/v1/admin/accounts/policy", `{"maxAccounts":-1}`, 400},
		{"policy not JSON", "PUT", "/v1/admin/accounts/policy", `registration=open`, 400},
		{"policy two objects", "PUT", "/v1/admin/accounts/policy", `{"registration":"open"}{"registration":"closed"}`, 400},
		{"invite note too long", "POST", "/v1/admin/accounts/invites", `{"note":"` + strings.Repeat("x", 121) + `"}`, 400},
		{"invite days 0", "POST", "/v1/admin/accounts/invites", `{"days":0}`, 400},
		{"invite days 91", "POST", "/v1/admin/accounts/invites", `{"days":91}`, 400},
		{"invite uses not settable", "POST", "/v1/admin/accounts/invites", `{"uses":5}`, 400},
		{"invite body too large", "POST", "/v1/admin/accounts/invites", big, 413},
		{"invite id not a number", "DELETE", "/v1/admin/accounts/invites/x", ``, 404},
		{"limits missing field", "PUT", ownerPath(alice, "/limits"), `{"maxKeys":1,"maxNodes":1,"ratePerMin":1}`, 400},
		{"limits negative", "PUT", ownerPath(alice, "/limits"), `{"maxKeys":-1,"maxNodes":1,"ratePerMin":1,"dailyQuota":1}`, 400},
		{"limits too large", "PUT", ownerPath(alice, "/limits"), `{"maxKeys":1,"maxNodes":1,"ratePerMin":1,"dailyQuota":1000000001}`, 400},
		{"limits wrong type", "PUT", ownerPath(alice, "/limits"), `{"maxKeys":"1","maxNodes":1,"ratePerMin":1,"dailyQuota":1}`, 400},
		{"limits unknown field", "PUT", ownerPath(alice, "/limits"), `{"maxKeys":1,"maxNodes":1,"ratePerMin":1,"dailyQuota":1,"maxBudget":5}`, 400},
		{"delete without confirm", "DELETE", ownerPath(alice, ""), `{}`, 400},
		{"delete wrong confirm", "DELETE", ownerPath(alice, ""), `{"confirm":"ALICE"}`, 400},
		{"delete no body", "DELETE", ownerPath(alice, ""), ``, 400},
		{"account id not a number", "POST", "/v1/admin/accounts/alice/disable", ``, 404},
		{"unknown action", "POST", ownerPath(alice, "/promote"), ``, 404},
		{"too deep", "POST", ownerPath(alice, "/disable/now"), ``, 404},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := e.do(c.method, c.path, adminKey, []byte(c.body), "Content-Type", "application/json")
			if r.status != c.status {
				t.Fatalf("%d, want %d: %s", r.status, c.status, r.body)
			}
			if code := errCode(t, r); code == "" {
				t.Fatal("no error code")
			}
		})
	}
	if u, err := e.st.User(alice.ID); err != nil || u.Status != store.UserActive {
		t.Fatal("a refused request changed the account")
	}
	if l, _ := e.st.AccountLimits(alice.Owner); l.MaxKeys != 5 {
		t.Fatalf("limits changed: %+v", l)
	}
	if e.st.RegistrationPolicy("") != store.RegistrationInvite || e.st.MaxAccounts(50) != 50 {
		t.Fatal("policy changed")
	}
	if inv, _ := e.st.Invites(); len(inv) != 0 {
		t.Fatal("an invite was created")
	}
}

// The caps a request leaves out keep their stored value. When that cannot be read the change is refused; it does not
// store them as 0, which means no cap.
func TestAdminAccountsAPILimitsUnreadable(t *testing.T) {
	e := accountEnv(t, nil)
	alice := e.mkAccount("alice")
	if _, err := e.st.DB().Exec(`UPDATE account_limits SET monthly_bytes='x', max_in_flight=4 WHERE owner_id=?`, alice.Owner); err != nil {
		t.Fatal(err)
	}
	r := e.do("PUT", ownerPath(alice, "/limits"), adminKey, []byte(`{"maxKeys":1,"maxNodes":1,"ratePerMin":1,"dailyQuota":1}`))
	if r.status != 500 || errCode(t, r) != "internal" {
		t.Errorf("unreadable limits: %d %s", r.status, r.body)
	}
	var keys, inFlight int
	var month string
	if err := e.st.DB().QueryRow(`SELECT max_keys,monthly_bytes,max_in_flight FROM account_limits WHERE owner_id=?`, alice.Owner).Scan(&keys, &month, &inFlight); err != nil {
		t.Fatal(err)
	}
	if keys != 5 || month != "x" || inFlight != 4 {
		t.Errorf("the refused request changed the limits: %d keys, %s bytes, %d in flight", keys, month, inFlight)
	}
}

func TestAdminAccountsAPINotFoundAndOtherOwners(t *testing.T) {
	e := accountEnv(t, nil)
	alice := e.mkAccount("alice")
	bob := e.mkAccount("bob")
	plain, err := e.st.CreateOwner("carol") // an owner with keys but no sign-in
	if err != nil {
		t.Fatal(err)
	}
	limits := `{"maxKeys":1,"maxNodes":1,"ratePerMin":1,"dailyQuota":1}`
	for _, id := range []int64{store.HomeOwner, plain.ID, 99999} {
		for _, c := range []struct{ method, rest, body string }{
			{"PUT", "/limits", limits}, {"POST", "/disable", ""}, {"POST", "/enable", ""}, {"DELETE", "", `{"confirm":"carol"}`},
		} {
			r := e.do(c.method, "/v1/admin/accounts/"+itoa64(id)+c.rest, adminKey, []byte(c.body))
			if r.status != http.StatusNotFound || errCode(t, r) != "not_found" || !strings.Contains(string(r.body), "no such account") {
				t.Fatalf("owner %d %s %s: %d %s", id, c.method, c.rest, r.status, r.body)
			}
		}
	}
	if r := e.do("DELETE", "/v1/admin/accounts/invites/99999", adminKey, nil); r.status != http.StatusNotFound {
		t.Fatalf("missing invite: %d", r.status)
	}
	// bob's handle does not delete alice, and actions on alice leave bob alone
	if r := e.do("DELETE", ownerPath(alice, ""), adminKey, []byte(`{"confirm":"bob"}`)); r.status != http.StatusBadRequest {
		t.Fatalf("cross confirm: %d", r.status)
	}
	if r := e.do("POST", ownerPath(alice, "/disable"), adminKey, nil); r.status != 200 {
		t.Fatalf("disable alice: %d %s", r.status, r.body)
	}
	if r := e.do("DELETE", ownerPath(alice, ""), adminKey, []byte(`{"confirm":"alice"}`)); r.status != 200 {
		t.Fatalf("delete alice: %d %s", r.status, r.body)
	}
	if u, err := e.st.User(bob.ID); err != nil || u.Status != store.UserActive {
		t.Fatalf("bob: %+v %v", u, err)
	}
	// a deleted account answers 404 like a missing one
	if r := e.do("POST", ownerPath(alice, "/enable"), adminKey, nil); r.status != http.StatusNotFound {
		t.Fatalf("deleted account: %d", r.status)
	}
	if r := e.do("DELETE", ownerPath(alice, ""), adminKey, []byte(`{"confirm":"alice"}`)); r.status != http.StatusNotFound {
		t.Fatalf("delete twice: %d", r.status)
	}
}

func TestAdminAccountsAPIFlow(t *testing.T) {
	e := accountEnv(t, nil)
	// policy
	r := e.do("GET", "/v1/admin/accounts/policy", adminKey, nil)
	if m := r.json(t); r.status != 200 || m["registration"] != "invite" || m["maxAccounts"] != 50.0 || m["accounts"] != 0.0 {
		t.Fatalf("policy: %d %s", r.status, r.body)
	}
	r = e.do("PUT", "/v1/admin/accounts/policy", adminKey, []byte(`{"registration":"open","maxAccounts":2}`))
	if m := r.json(t); r.status != 200 || m["registration"] != "open" || m["maxAccounts"] != 2.0 {
		t.Fatalf("set policy: %d %s", r.status, r.body)
	}
	if e.st.RegistrationPolicy("") != store.RegistrationOpen || e.st.MaxAccounts(50) != 2 {
		t.Fatal("policy not stored")
	}
	// invites: single use, shown once, listed with a state, revoked
	r = e.do("POST", "/v1/admin/accounts/invites", adminKey, []byte(`{"note":"for alice","days":2}`))
	m := r.json(t)
	inv, _ := m["invite"].(map[string]any)
	code, _ := m["code"].(string)
	if r.status != 201 || len(code) != 32 || inv["usesLeft"] != 1.0 || inv["state"] != "active" || inv["note"] != "for alice" ||
		m["link"] != testOrigin+"/account/register?invite="+code || r.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("invite: %d %s", r.status, r.body)
	}
	if !e.st.InviteValid(code) {
		t.Fatal("invite not valid")
	}
	if exp, _ := time.Parse(time.RFC3339, inv["expiresAt"].(string)); time.Until(exp) < 47*time.Hour || time.Until(exp) > 49*time.Hour {
		t.Fatalf("expiry %v", exp)
	}
	r = e.do("POST", "/v1/admin/accounts/invites", adminKey, []byte(`{}`)) // default: 7 days, no note
	second := r.json(t)["invite"].(map[string]any)
	r = e.do("GET", "/v1/admin/accounts/invites", adminKey, nil)
	list, _ := r.json(t)["invites"].([]any)
	if r.status != 200 || len(list) != 2 || strings.Contains(string(r.body), code) || strings.Contains(string(r.body), "hash") {
		t.Fatalf("invites: %d %s", r.status, r.body)
	}
	r = e.do("DELETE", "/v1/admin/accounts/invites/"+fmt.Sprint(second["id"]), adminKey, nil)
	if r.status != 200 {
		t.Fatalf("revoke: %d %s", r.status, r.body)
	}
	if r := e.do("DELETE", "/v1/admin/accounts/invites/"+fmt.Sprint(second["id"]), adminKey, nil); r.status != http.StatusNotFound {
		t.Fatalf("revoke twice: %d", r.status)
	}
	r = e.do("GET", "/v1/admin/accounts/invites", adminKey, nil)
	if !strings.Contains(string(r.body), `"state":"revoked"`) {
		t.Fatalf("revoked state: %s", r.body)
	}

	// an account with a client key and a connected device
	alice := e.mkAccount("alice")
	bob := e.mkAccount("bob")
	_, secret, err := e.st.CreateOwnerKey(e.cfg.KeyPepper, store.NewKey{Owner: alice.Owner, Name: "alice.laptop", Kind: store.KindClient}, 5)
	if err != nil {
		t.Fatal(err)
	}
	e.ownerNode(alice.Owner, "alice.pi", []string{"alice-model"})
	if r := e.do("POST", "/v1/models/alice-model/run", secret, jpegBytes(t)); r.status != 200 {
		t.Fatalf("before: %d %s", r.status, r.body)
	}
	if _, _, err := e.st.CreateSession(alice.ID, "10.0.0.1", "test", time.Hour); err != nil { // "lastSeen"
		t.Fatal(err)
	}
	// list, paged
	r = e.do("GET", "/v1/admin/accounts?limit=1", adminKey, nil)
	m = r.json(t)
	accts, _ := m["accounts"].([]any)
	if r.status != 200 || m["total"] != 2.0 || m["limit"] != 1.0 || len(accts) != 1 {
		t.Fatalf("list: %d %s", r.status, r.body)
	}
	a := accts[0].(map[string]any)
	if a["handle"] != "alice" || a["owner"] != float64(alice.Owner) || a["status"] != "active" || a["passkeys"] != 1.0 ||
		a["keys"] != 1.0 || a["nodes"] != 1.0 || a["createdAt"] == nil || a["lastSeen"] == nil || strings.Contains(string(r.body), "webauthn") {
		t.Fatalf("row: %v", a)
	}
	if r := e.do("GET", "/v1/admin/accounts?limit=10&offset=1", adminKey, nil); !strings.Contains(string(r.body), `"handle":"bob"`) ||
		strings.Contains(string(r.body), `"handle":"alice"`) {
		t.Fatalf("offset: %s", r.body)
	}
	// limits
	r = e.do("PUT", ownerPath(alice, "/limits"), adminKey, []byte(`{"maxKeys":1,"maxNodes":2,"ratePerMin":30,"dailyQuota":500}`))
	if r.status != 200 {
		t.Fatalf("limits: %d %s", r.status, r.body)
	}
	if l, _ := e.st.AccountLimits(alice.Owner); l != (store.Limits{MaxKeys: 1, MaxNodes: 2, RatePerMin: 30, DailyQuota: 500}) {
		t.Fatalf("limits %+v", l)
	}
	if l, _ := e.st.AccountLimits(bob.Owner); l.MaxKeys != 5 {
		t.Fatal("bob's limits changed")
	}
	// disable: keys refused, device disconnected; enable brings them back
	r = e.do("POST", ownerPath(alice, "/disable"), adminKey, nil)
	if m := r.json(t); r.status != 200 || m["keys"] != 2.0 || m["account"].(map[string]any)["status"] != "disabled" {
		t.Fatalf("disable: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/v1/models/alice-model/run", secret, jpegBytes(t)); r.status != http.StatusUnauthorized {
		t.Fatalf("disabled key: %d", r.status)
	}
	r = e.do("POST", ownerPath(alice, "/enable"), adminKey, nil)
	if m := r.json(t); r.status != 200 || m["keys"] != 2.0 {
		t.Fatalf("enable: %d %s", r.status, r.body)
	}
	if k, _ := e.st.OwnerKeys(alice.Owner, false); len(k) != 2 || !k[0].Enabled || !k[1].Enabled {
		t.Fatalf("keys not re-enabled: %+v", k)
	}
	e.ownerNode(alice.Owner, "alice.pi2", []string{"alice-model2"})
	// delete: keys revoked, devices gone, sign-in data removed
	r = e.do("DELETE", ownerPath(alice, ""), adminKey, []byte(`{"confirm":"alice"}`))
	if m := r.json(t); r.status != 200 || m["revokedKeys"] != 3.0 || m["account"].(map[string]any)["handle"] != "alice" {
		t.Fatalf("delete: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/v1/models/alice-model/run", secret, jpegBytes(t)); r.status != http.StatusUnauthorized {
		t.Fatalf("deleted account's key: %d", r.status)
	}
	for i := 0; ; i++ {
		online := false
		for _, n := range e.srv.Nodes().Snapshot() {
			if strings.HasPrefix(n.Name, "alice.") && n.Online {
				online = true
			}
		}
		if !online {
			break
		}
		if i > 300 {
			t.Fatal("a deleted account's device is still connected")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if k, _ := e.st.OwnerKeys(alice.Owner, false); len(k) != 0 {
		t.Fatalf("active keys left: %+v", k)
	}
	if pk, _ := e.st.Passkeys(alice.ID); len(pk) != 0 {
		t.Fatal("passkeys left")
	}
	if n, _ := e.st.RecoveryCodesLeft(alice.ID); n != 0 {
		t.Fatal("recovery codes left")
	}
	if _, err := e.st.UserByOwner(alice.Owner); err == nil {
		t.Fatal("user left")
	}
	r = e.do("GET", "/v1/admin/accounts/policy", adminKey, nil)
	if r.json(t)["accounts"] != 1.0 {
		t.Fatalf("count after delete: %s", r.body)
	}
	// every action is in the account events, as an admin action
	ev, _ := e.st.AccountEvents(0, 100)
	seen := map[string]int{}
	for _, x := range ev {
		if x.Actor == "admin" {
			seen[x.Event]++
		}
	}
	for ev, n := range map[string]int{"policy-changed": 1, "invite-created": 2, "invite-revoked": 1, "limits-changed": 1,
		"account-disabled": 1, "account-enabled": 1, "account-deleted": 1} {
		if seen[ev] != n {
			t.Errorf("%s events: %d, want %d (%v)", ev, seen[ev], n, seen)
		}
	}
}

// The dashboard's delete goes through the same function: the confirmation is required and the event is written.
func TestAdminDashboardDeletesAccount(t *testing.T) {
	e := accountEnv(t, nil)
	admin := login(t, e)
	alice := e.mkAccount("alice")
	_, page, _ := admin.get("/admin/accounts")
	tok := csrfOf(t, page)
	if !strings.Contains(page, `action="/admin/accounts/`+itoa64(alice.ID)+`/delete"`) {
		t.Fatal("no delete form")
	}
	if st, _, _ := admin.post("/admin/accounts/"+itoa64(alice.ID)+"/delete", url.Values{"confirm": {"alice"}}); st != http.StatusForbidden {
		t.Fatalf("delete without csrf: %d", st)
	}
	if st, body, _ := admin.post("/admin/accounts/"+itoa64(alice.ID)+"/delete", url.Values{"csrf": {tok}, "confirm": {"bob"}}); st != 400 ||
		!strings.Contains(body, "type the account") {
		t.Fatalf("wrong confirm: %d", st)
	}
	if _, err := e.st.User(alice.ID); err != nil {
		t.Fatal("deleted without the confirmation")
	}
	if st, _, _ := admin.post("/admin/accounts/"+itoa64(alice.ID)+"/delete", url.Values{"csrf": {tok}, "confirm": {"alice"}}); st != http.StatusSeeOther {
		t.Fatalf("delete: %d", st)
	}
	if _, err := e.st.User(alice.ID); err == nil {
		t.Fatal("not deleted")
	}
	if st, _, _ := admin.post("/admin/accounts/"+itoa64(alice.ID)+"/delete", url.Values{"csrf": {tok}, "confirm": {"alice"}}); st != http.StatusNotFound {
		t.Fatalf("delete twice: %d", st)
	}
	_, page, _ = admin.get("/admin/accounts")
	if !strings.Contains(page, "account-deleted") {
		t.Fatal("no event on the page")
	}
	// the cap set in the dashboard is the API's
	admin.post("/admin/accounts/policy", url.Values{"csrf": {tok}, "registration": {"invite"}, "maxAccounts": {"7"}})
	if e.st.MaxAccounts(50) != 7 {
		t.Fatal("cap not stored")
	}
}
