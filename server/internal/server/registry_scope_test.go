// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/nodes"
	"kinherd.dev/hub/server/internal/probe"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

// scopeEnv is a hub with the operator and two accounts (Alice, Bob). Each files registry results with a node key
// (its own model id, a private version of an operator model, its own device) and a recipe status from a node
// whose device only it has; each has a probed node for estimates.
type scopeEnv struct {
	*env
	alice, bob             int64
	aliceKey, bobKey       string // client keys
	aliceNode, bobNode     string // node keys
	operatorKey, opNodeKey string // the operator's client and node keys
}

// Markers each party's rows carry; a foreign party's marker must never reach a caller.
var scopeMarkers = map[string][]string{
	"alice": {"alice-model", "alice-ver", "AliceCo", "AliceRecipe"},
	"bob":   {"bob-model", "bob-ver", "BobCo", "BobRecipe"},
}

func newScopeEnv(t *testing.T) *scopeEnv {
	t.Helper()
	e := &scopeEnv{env: newEnv(t, trustSeedKeys)} // the seed recipes are listed only when their key is trusted
	e.operatorKey = e.ownerKey("op-app", store.KindClient, store.HomeOwner)
	e.opNodeKey = e.ownerKey("op-node", store.KindNode, store.HomeOwner)
	submit(t, e.env, adminKey, `{"model":"op-model","version":"1.0","device":{"manufacturer":"OpCo","model":"Op Board"},"status":"works"}`)
	submit(t, e.env, e.opNodeKey, `{"model":"op-node-model","version":"1.0","device":{"manufacturer":"OpNode","model":"Board N"},"status":"works"}`)
	for _, who := range []string{"alice", "bob"} {
		co := strings.ToUpper(who[:1]) + who[1:]
		owner, nodeKey, nodeKeyID := ownerNode(t, e.env, co, who+"-node", false)
		client := e.ownerKey(who+"-app", store.KindClient, owner)
		submit(t, e.env, nodeKey, `{"results":[
			{"model":"`+who+`-model","version":"1.0","device":{"manufacturer":"`+co+`Co","model":"`+co+` One"},"status":"works","backend":"cpu"},
			{"model":"op-model","version":"`+who+`-ver","device":{"manufacturer":"`+co+`Co","model":"`+co+` One"},"status":"works","backend":"cpu"}]}`)
		e.srv.ingestRecipeStatus(&nodes.Node{Name: who + "-node", KeyID: nodeKeyID,
			Device: protocol.Device{Manufacturer: co + "Recipe", Model: "R1", OS: "Android 14"}},
			protocol.RecipeStatus{Recipe: "google-pixel-7-pro", Version: 1, Status: "applied"})
		// A probed node of the account, for /v1/nodes/{name}/estimate.
		k, _, err := e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: who + "-pi", Kind: store.KindNode, Owner: owner})
		if err != nil {
			t.Fatal(err)
		}
		p, err := probe.Parse(fixture(t, "rpi5-probe.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := e.st.PutProbe(who+"-pi", k.ID, p.JSON(), p.Class().Key(), p.Excluded(), time.Now()); err != nil {
			t.Fatal(err)
		}
		if who == "alice" {
			e.alice, e.aliceKey, e.aliceNode = owner, client, nodeKey
		} else {
			e.bob, e.bobKey, e.bobNode = owner, client, nodeKey
		}
	}
	return e
}

func modelVersions(t *testing.T, body []byte) map[string]bool {
	t.Helper()
	var v struct {
		Models []store.ModelEntry `json:"models"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatalf("models: %v %s", err, body)
	}
	out := map[string]bool{}
	for _, m := range v.Models {
		out[m.ID+"@"+m.Version] = true
	}
	return out
}

func deviceMakers(t *testing.T, body []byte) map[string]bool {
	t.Helper()
	var v struct {
		Devices []store.Device `json:"devices"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatalf("devices: %v %s", err, body)
	}
	out := map[string]bool{}
	for _, d := range v.Devices {
		out[d.Manufacturer] = true
	}
	return out
}

// TestRegistryListsOwnerScoped: /v1/registry/models and /devices show a key the operator's and seed rows plus its
// own owner's, the admin key everything, and the /public lists the operator's and seed rows only.
func TestRegistryListsOwnerScoped(t *testing.T) {
	e := newScopeEnv(t)
	operator := []string{"op-model@1.0", "op-node-model@1.0"}
	opDevices := []string{"OpCo", "OpNode"}
	for _, c := range []struct {
		name       string
		path, key  string
		models     []string // must be listed
		notModels  []string // must not be listed
		devices    []string
		notDevices []string
	}{
		{"admin models", "/v1/registry/models", adminKey,
			append(operator, "alice-model@1.0", "op-model@alice-ver", "bob-model@1.0", "op-model@bob-ver"), nil, nil, nil},
		{"admin devices", "/v1/registry/devices", adminKey, nil, nil,
			append(opDevices, "AliceCo", "AliceRecipe", "BobCo", "BobRecipe"), nil},
		{"alice client models", "/v1/registry/models", e.aliceKey,
			append(operator, "alice-model@1.0", "op-model@alice-ver"), []string{"bob-model@1.0", "op-model@bob-ver"}, nil, nil},
		{"bob client models", "/v1/registry/models", e.bobKey,
			append(operator, "bob-model@1.0", "op-model@bob-ver"), []string{"alice-model@1.0", "op-model@alice-ver"}, nil, nil},
		{"alice client devices", "/v1/registry/devices", e.aliceKey, nil, nil,
			append(opDevices, "AliceCo", "AliceRecipe"), []string{"BobCo", "BobRecipe"}},
		{"bob client devices", "/v1/registry/devices", e.bobKey, nil, nil,
			append(opDevices, "BobCo", "BobRecipe"), []string{"AliceCo", "AliceRecipe"}},
		{"operator client models", "/v1/registry/models", e.operatorKey,
			operator, []string{"alice-model@1.0", "op-model@alice-ver", "bob-model@1.0", "op-model@bob-ver"}, nil, nil},
		{"operator client devices", "/v1/registry/devices", e.operatorKey, nil, nil,
			opDevices, []string{"AliceCo", "AliceRecipe", "BobCo", "BobRecipe"}},
		{"public models", "/public/v1/registry/models", "",
			operator, []string{"alice-model@1.0", "op-model@alice-ver", "bob-model@1.0", "op-model@bob-ver"}, nil, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := e.do("GET", c.path, c.key, nil)
			if r.status != 200 {
				t.Fatalf("%d %s", r.status, r.body)
			}
			if strings.HasSuffix(c.path, "/models") {
				got := modelVersions(t, r.body)
				for _, m := range c.models {
					if !got[m] {
						t.Errorf("missing %s", m)
					}
				}
				for _, m := range c.notModels {
					if got[m] {
						t.Errorf("lists foreign %s", m)
					}
				}
				if !got["clip-l14-336@1"] && !hasPrefix(got, "clip-l14-336@") {
					t.Errorf("seed catalogue missing: %v", got)
				}
				return
			}
			got := deviceMakers(t, r.body)
			for _, d := range c.devices {
				if !got[d] {
					t.Errorf("missing %s", d)
				}
			}
			for _, d := range c.notDevices {
				if got[d] {
					t.Errorf("lists foreign %s", d)
				}
			}
		})
	}
	// Public devices: seed and operator rows only (an operator node's row and accounts' rows are not public).
	got := string(e.do("GET", "/public/v1/registry/devices", "", nil).body)
	if !strings.Contains(got, "OpCo") || strings.Contains(got, "OpNode") {
		t.Fatalf("public devices: %s", got)
	}
}

func hasPrefix(m map[string]bool, p string) bool {
	for k := range m {
		if strings.HasPrefix(k, p) {
			return true
		}
	}
	return false
}

// TestRegistryNoForeignRows is the regression sweep: no registry, model, device, probe, estimate or recipe read
// path hands a key (or no key) another owner's model id or device. Node keys may read none of the keyed lists
// (403); they are swept too, so a future opening of those paths stays scoped.
func TestRegistryNoForeignRows(t *testing.T) {
	e := newScopeEnv(t)
	facts := []byte(`{"device":{"manufacturer":"Raspberry Pi","model":"Raspberry Pi 5","ramMB":8192,"accelerators":["cpu"]}}`)
	type call struct{ method, path string }
	keyed := []call{{"GET", "/v1/registry"}, {"GET", "/v1/registry?latest=1"}, {"GET", "/v1/registry/devices"}, {"GET", "/v1/registry/models"},
		{"GET", "/v1/registry/probes"}, {"GET", "/v1/models"}, {"POST", "/v1/estimate"}}
	public := []call{{"GET", "/public/v1/registry"}, {"GET", "/public/v1/registry/devices"}, {"GET", "/public/v1/registry/models"},
		{"GET", "/public/v1/registry/index"}, {"GET", "/public/v1/registry/recipes"}, {"GET", "/public/v1/registry/probes"},
		{"GET", "/public/registry"}, {"POST", "/public/v1/estimate"}, {"POST", "/v1/estimate"}}
	check := func(who, key string, c call, forbidden []string) {
		t.Helper()
		var body []byte
		if c.method == "POST" {
			body = facts
		}
		r := e.do(c.method, c.path, key, body)
		if r.status == 403 && strings.HasSuffix(who, " node") { // node keys read no registry list at all
			return
		}
		if r.status != 200 {
			t.Fatalf("%s %s %s: %d %s", who, c.method, c.path, r.status, r.body)
		}
		for _, f := range forbidden {
			if strings.Contains(string(r.body), f) {
				t.Errorf("%s %s %s shows %q", who, c.method, c.path, f)
			}
		}
	}
	callers := []struct {
		who, key, ownNode string
		foreign           []string
	}{
		{"alice client", e.aliceKey, "alice-pi", scopeMarkers["bob"]},
		{"alice node", e.aliceNode, "", scopeMarkers["bob"]},
		{"bob client", e.bobKey, "bob-pi", scopeMarkers["alice"]},
		{"bob node", e.bobNode, "", scopeMarkers["alice"]},
		{"operator client", e.operatorKey, "", append(append([]string{}, scopeMarkers["alice"]...), scopeMarkers["bob"]...)},
	}
	for _, c := range callers {
		calls := keyed
		if c.ownNode != "" {
			calls = append(calls, call{"GET", "/v1/nodes/" + c.ownNode + "/estimate"}, call{"GET", "/v1/nodes/" + c.ownNode + "/probe"})
		}
		for _, x := range calls {
			check(c.who, c.key, x, c.foreign)
		}
	}
	everyone := append(append([]string{}, scopeMarkers["alice"]...), scopeMarkers["bob"]...)
	for _, x := range public {
		check("anonymous", "", x, everyone)
	}
	// The own rows do reach their owner (the scoping is not an empty list).
	if b := string(e.do("GET", "/v1/nodes/alice-pi/estimate", e.aliceKey, nil).body); !strings.Contains(b, "alice-model") {
		t.Fatalf("alice's estimate lacks her own model: %.300s", b)
	}
	// Foreign nodes stay 404.
	if r := e.do("GET", "/v1/nodes/bob-pi/estimate", e.aliceKey, nil); r.status != 404 {
		t.Fatalf("foreign estimate: %d", r.status)
	}
}

// TestRecipeStatusDeviceProvenance: an account's node reporting a recipe status files its device as a node row
// (not an operator row), so it is neither public nor counted among the verified devices listed publicly; the
// operator's nodes still file operator rows.
func TestRecipeStatusDeviceProvenance(t *testing.T) {
	e := newScopeEnv(t)
	k, _, err := e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: "op-tv", Kind: store.KindNode})
	if err != nil {
		t.Fatal(err)
	}
	e.srv.ingestRecipeStatus(&nodes.Node{Name: "op-tv", KeyID: k.ID, Device: protocol.Device{Manufacturer: "OpRecipe", Model: "T1"}},
		protocol.RecipeStatus{Recipe: "google-pixel-7-pro", Version: 1, Status: "applied"})
	prov := map[string]string{}
	ds, _ := e.st.Devices()
	for _, d := range ds {
		prov[d.Manufacturer] = d.Provenance
	}
	if prov["AliceRecipe"] != store.ProvNode || prov["BobRecipe"] != store.ProvNode || prov["OpRecipe"] != store.ProvOperator {
		t.Fatalf("provenance: %v", prov)
	}
	body := string(e.do("GET", "/public/v1/registry/recipes", "", nil).body)
	if !strings.Contains(body, "OpRecipe") || strings.Contains(body, "AliceRecipe") || !strings.Contains(body, `"verifiedOn":3`) {
		t.Fatalf("public recipes: %s", body)
	}
	if b := string(e.do("GET", "/public/v1/registry/devices", "", nil).body); !strings.Contains(b, "OpRecipe") || strings.Contains(b, "AliceRecipe") {
		t.Fatalf("public devices: %s", b)
	}
}

// TestRegistryListsSingleOwner: on a hub without accounts a client key lists every model and device row, as
// before the scoping (rows no result references, and unattributed ones, included).
func TestRegistryListsSingleOwner(t *testing.T) {
	e := newEnv(t, nil)
	nodeKey := e.key("tv", store.KindNode, nil, 0)
	client := e.key("app", store.KindClient, nil, 0)
	submit(t, e, nodeKey, `{"model":"home-model","version":"2","device":{"manufacturer":"HomeCo","model":"H1"},"status":"works"}`)
	if _, err := e.st.AddResult(store.Result{Model: "legacy-model", Version: "1", Device: store.Device{Manufacturer: "Legacy", Model: "L"},
		Status: "works", Source: "auto", SubmittedBy: "gone", Owner: 0}); err != nil {
		t.Fatal(err)
	}
	_, _ = e.st.DB().Exec(`UPDATE results SET owner_id=0 WHERE model_id='legacy-model'`)
	_, _ = e.st.DB().Exec(`INSERT INTO devices(name,manufacturer,model,soc,os,ram_mb,accelerators,notes,provenance) VALUES('o','Orphan','O','','',0,'[]','','node')`)
	for _, p := range []string{"/v1/registry/models", "/v1/registry/devices"} {
		all, scoped := e.do("GET", p, adminKey, nil).body, e.do("GET", p, client, nil).body
		if string(all) != string(scoped) {
			t.Fatalf("%s: a single-owner hub's client key lists less than the admin key:\n%s\n%s", p, all, scoped)
		}
	}
}
