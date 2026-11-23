// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/store"
)

// Pairing the same device again (same name) on an account offers to replace the old entry; replacing frees its
// slot (also at the device limit) and the new key gets the old name, so its shares and recipe state carry over.
func TestAccountReplacesARepairedDevice(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) {
		c.Accounts.Registration = store.RegistrationOpen
		c.Accounts.Defaults.MaxNodes = 1
	})
	alice := e.acctBrowser()
	alice.register(newAuthenticator(), "alice", "")
	start := func() deviceStart {
		r := e.do("POST", "/v1/nodes/pair/device", "", []byte(`{"name":"tv","device":{"manufacturer":"TCL","model":"C805"}}`))
		var d deviceStart
		_ = json.Unmarshal(r.body, &d)
		if r.status != 200 {
			t.Fatalf("device start: %d %s", r.status, r.body)
		}
		return d
	}
	tok := alice.csrf("/account/devices")
	d := start()
	alice.form("/account/devices", tok, url.Values{"code": {d.UserCode}, "decision": {"approve"}})
	first := poll(e, d)
	var got struct{ Name string }
	_ = json.Unmarshal(first.body, &got)
	if first.status != 200 || got.Name != "alice.tv" {
		t.Fatalf("first pairing: %d %s", first.status, first.body)
	}
	users, _ := e.st.Users()
	owner := users[0].Owner
	oldKeys, _ := e.st.OwnerKeys(owner, false)

	// the same device pairs again after a reset: the lookup warns and offers Replace (checked: the old one is offline)
	d2 := start()
	_, body := alice.form("/account/devices", tok, url.Values{"code": {d2.UserCode}})
	if !strings.Contains(body, "You already have a device named tv (not connected)") || !strings.Contains(body, `name="replace" value="1" checked`) {
		t.Fatalf("no replace offer: %s", body)
	}
	// without replacing, the limit holds
	if res, body := alice.form("/account/devices", tok, url.Values{"code": {d2.UserCode}, "decision": {"approve"}}); res.StatusCode != http.StatusConflict || !strings.Contains(body, "device limit") {
		t.Fatalf("approve without replace at the limit: %d", res.StatusCode)
	}
	res, body := alice.form("/account/devices", tok, url.Values{"code": {d2.UserCode}, "decision": {"approve"}, "replace": {"1"}})
	if res.StatusCode != 200 || !strings.Contains(body, "It replaces your earlier tv") {
		t.Fatalf("replace: %d %s", res.StatusCode, body)
	}
	if k, _ := e.st.KeyByID(oldKeys[0].ID); k.RevokedAt == nil {
		t.Fatal("old device key not revoked")
	}
	second := poll(e, d2)
	_ = json.Unmarshal(second.body, &got)
	if second.status != 200 || got.Name != "alice.tv" {
		t.Fatalf("replacement name: %d %s", second.status, second.body)
	}
	if n, _ := e.st.OwnerNodeSlots(owner); n != 1 {
		t.Fatalf("slots after replace: %d", n)
	}
	// a request with another name is not offered a replacement
	r := e.do("POST", "/v1/nodes/pair/device", "", []byte(`{"name":"laptop"}`))
	var d3 deviceStart
	_ = json.Unmarshal(r.body, &d3)
	if _, body := alice.form("/account/devices", tok, url.Values{"code": {d3.UserCode}}); strings.Contains(body, "You already have a device named") {
		t.Fatal("replace offered for a different name")
	}
	// replace=1 for a name the account does not have changes nothing else
	before, _ := e.st.OwnerKeys(owner, false)
	alice.form("/account/devices", tok, url.Values{"code": {d3.UserCode}, "decision": {"approve"}, "replace": {"1"}})
	if after, _ := e.st.OwnerKeys(owner, false); len(after) != len(before) {
		t.Fatal("replace removed an unrelated device")
	}
}

// Nodes lists paired devices that are not connected, with Remove (their key is revoked).
func TestDashboardNodesListsOfflineDevices(t *testing.T) {
	e := newEnv(t, nil)
	_, _, err := e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: "Linux-arm64", Kind: store.KindNode})
	if err != nil {
		t.Fatal(err)
	}
	e.key("laptop", "client", nil, 0)
	b := login(t, e)
	st, page, _ := b.get("/admin/nodes")
	if st != 200 || !strings.Contains(page, "Paired, not connected") || !strings.Contains(page, "<strong>Linux-arm64</strong>") || strings.Contains(page, "<strong>laptop</strong>") {
		t.Fatalf("nodes page: %d %s", st, page)
	}
	ks, _ := e.st.ListKeys(false)
	var id int64
	for _, k := range ks {
		if k.Name == "Linux-arm64" {
			id = k.ID
		}
	}
	st, _, h := b.post("/admin/keys/"+itoa64(id)+"/revoke", url.Values{"csrf": {csrfOf(t, page)}, "back": {"nodes"}})
	if st != http.StatusSeeOther || h.Get("Location") != "/admin/nodes" {
		t.Fatalf("remove: %d %s", st, h.Get("Location"))
	}
	if _, page, _ = b.get("/admin/nodes"); strings.Contains(page, "Linux-arm64") {
		t.Fatal("removed device still listed")
	}
}
