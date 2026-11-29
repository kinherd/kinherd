// SPDX-License-Identifier: Apache-2.0

package server

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/revocation"
	"kinherd.dev/hub/server/internal/store"
)

func (p *provEnv) request(t *testing.T, id, key string) map[string]any {
	t.Helper()
	r := p.call("GET", "/v1/provision-requests/"+id, key, nil)
	if r.status != 200 {
		t.Fatalf("details %s: %d %s", id, r.status, r.body)
	}
	return r.json(t)
}

func (p *provEnv) outboxReasons(t *testing.T, typ string) map[string]int {
	t.Helper()
	evs, err := p.st.EventsAfter(0, 1000, store.AllOwners)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]int{}
	for _, e := range evs {
		if e.Type != typ {
			continue
		}
		for _, r := range []string{store.ReasonClosed, store.ReasonExpired, store.ReasonRevoked, store.ReasonWithdrawn, store.ReasonLeftGroup, store.ReasonDeviceRemoved} {
			if strings.Contains(string(e.Body), `"reason":"`+r+`"`) {
				out[r]++
			}
		}
	}
	return out
}

// Applying a revocation list closes the open requests whose recipe or packages it names (reason "revoked") and
// withdraws their opt-ins; a recipe whose package is revoked cannot be requested.
func TestProvisionRevocationListClosesRequests(t *testing.T) {
	p := provisionEnv(t, true)
	p.storeRecipe("chat-b", p.priv)
	p.storeRecipe("chat-c", p.priv)
	byRecipe := provID(t, p.create(p.aliceKey, nil))
	byPackage := provID(t, p.create(p.aliceKey, func(m map[string]any) { m["recipeId"] = "chat-b" }))
	if r := p.call("POST", "/v1/provision-requests/"+byRecipe+"/optins", p.bobKey, map[string]any{"nodeKeyId": p.bobNode}); r.status != 201 {
		t.Fatalf("opt-in: %d %s", r.status, r.body)
	}
	now := time.Now().UTC().Truncate(time.Second)
	up := func(serial int64, pkgs []revocation.Package, recs []revocation.Recipe) {
		t.Helper()
		if r := p.do("POST", "/v1/admin/revocations", adminKey, revDoc(t, p.priv, serial, now, now.Add(24*time.Hour), pkgs, recs)); r.status != 201 {
			t.Fatalf("revocation upload: %d %s", r.status, r.body)
		}
	}
	up(1, nil, []revocation.Recipe{{ID: "group-chat", Version: 2}})
	d := p.request(t, byRecipe, p.bobKey)
	req := d["request"].(map[string]any)
	if req["status"] != "closed" || req["closedReason"] != "revoked" || d["optins"].(map[string]any)["withdrawn"].(float64) != 1 {
		t.Fatalf("revoked recipe: %v", d)
	}
	if st := p.request(t, byPackage, p.bobKey)["request"].(map[string]any)["status"]; st != "open" {
		t.Fatalf("an unrelated request was closed: %v", st)
	}
	up(2, []revocation.Package{{ID: "stub-embed", Version: "1.0.0"}}, []revocation.Recipe{{ID: "group-chat", Version: 2}})
	if req := p.request(t, byPackage, p.aliceKey)["request"].(map[string]any); req["status"] != "closed" || req["closedReason"] != "revoked" {
		t.Fatalf("revoked package: %v", req)
	}
	if r := p.create(p.aliceKey, func(m map[string]any) { m["recipeId"] = "chat-c" }); r.status != 400 || !strings.Contains(string(r.body), "revoked") {
		t.Fatalf("a recipe with a revoked package requested: %d %s", r.status, r.body)
	}
	if c := p.outboxReasons(t, EventProvisionClosed); c[store.ReasonRevoked] != 2 {
		t.Fatalf("provision.closed revoked events: %v", c)
	}
	if c := p.outboxReasons(t, EventProvisionWithdrawn); c[store.ReasonRevoked] != 1 {
		t.Fatalf("provision.withdrawn revoked events: %v", c)
	}
	p.waitEvents(t, p.bob, "provision-withdrawn")
	p.waitEvents(t, p.alice, "provision-closed")
}

// A list that is in force but whose hook did not run (here: loaded directly) is still applied by details and by
// opt-in: the request reads as closed with reason "revoked" and takes no opt-in.
func TestProvisionRevocationRecheckedOnReadAndOptin(t *testing.T) {
	p := provisionEnv(t, true)
	p.storeRecipe("chat-b", p.priv)
	a := provID(t, p.create(p.aliceKey, nil))
	b := provID(t, p.create(p.aliceKey, func(m map[string]any) { m["recipeId"] = "chat-b" }))
	now := time.Now().UTC().Truncate(time.Second)
	l, err := revocation.Parse(revDoc(t, p.priv, 1, now, now.Add(24*time.Hour), nil, []revocation.Recipe{{ID: "group-chat"}, {ID: "chat-b"}}))
	if err != nil {
		t.Fatal(err)
	}
	if err := p.st.AddRevocationListStep(store.RevocationList{Serial: l.Serial, Doc: string(l.Canonical()), NotAfter: l.NotAfter}, revocation.MaxStep); err != nil {
		t.Fatal(err)
	}
	p.srv.loadRevocations() // in force, but no provision check ran
	if r := p.call("POST", "/v1/provision-requests/"+a+"/optins", p.bobKey, map[string]any{"nodeKeyId": p.bobNode}); r.status != 409 || !strings.Contains(string(r.body), "revoked") {
		t.Fatalf("opt-in to a revoked recipe: %d %s", r.status, r.body)
	}
	if req := p.request(t, b, p.bobKey)["request"].(map[string]any); req["status"] != "closed" || req["closedReason"] != "revoked" {
		t.Fatalf("details of a revoked request: %v", req)
	}
	g := strconv.FormatInt(p.group, 10)
	if r := p.call("GET", "/v1/groups/"+g+"/provision-requests", p.bobKey, nil); len(r.json(t)["requests"].([]any)) != 0 {
		t.Fatalf("revoked requests listed: %s", r.body)
	}
}

// Revoking a node key through the account API withdraws its opt-in in the database and tells its owner.
func TestProvisionRevokedDeviceWithdrawn(t *testing.T) {
	p := provisionEnv(t, true)
	id := provID(t, p.create(p.aliceKey, nil))
	if r := p.call("POST", "/v1/provision-requests/"+id+"/optins", p.bobKey, map[string]any{"nodeKeyId": p.bobNode}); r.status != 201 {
		t.Fatal(r.status)
	}
	if err := p.st.RevokeOwnerKey(p.bob, p.bobNode); err != nil {
		t.Fatal(err)
	}
	var st string
	if err := p.st.DB().QueryRow(`SELECT status FROM provision_optins WHERE node_key_id=?`, p.bobNode).Scan(&st); err != nil || st != store.OptinWithdrawn {
		t.Fatalf("stored status %q %v", st, err)
	}
	if c := p.outboxReasons(t, EventProvisionWithdrawn); c[store.ReasonDeviceRemoved] != 1 {
		t.Fatalf("device-removed events: %v", c)
	}
}
