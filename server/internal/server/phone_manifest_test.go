// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

// phoneModels is the models list of the Android app's hello and heartbeat (NodeProtocol.models): clip with digest as its
// manifestSha256 ("": an app from before the field), and pets from an unsigned package, which never has one.
func phoneModels(t *testing.T, digest string) []protocol.Model {
	t.Helper()
	field := ""
	if digest != "" {
		field = `,"manifestSha256":"` + digest + `"`
	}
	var out []protocol.Model
	if err := json.Unmarshal([]byte(`[
		{"id":"clip","version":"1","task":"image-embedding","backend":null,"state":"unloaded","name":"CLIP","memoryMB":40,
		 "input":"image 224 center-crop NHWC uint8","output":"embedding 768"`+field+`},
		{"id":"pets","version":"2","task":"image-classification","backend":null,"state":"unloaded","name":"Pets","memoryMB":24,
		 "input":"image 224 resize NHWC uint8","output":"labels top5"}]`), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// phoneView is what the owner of a phone, a friend in a group and a stranger on the market get of its two models: the
// offers in the order the hub routes, with prices, and the model, device and listing lists. A second device on the market
// offers the same models for more.
func phoneView(t *testing.T, creditsMode bool, digest func(stored string) string) string {
	t.Helper()
	priv, trust := publisher(t)
	e := accountEnv(t, func(c *config.Config) {
		trust(c)
		c.Market.Enabled = true
		if creditsMode {
			c.Market.PriceTable, c.Market.MinPrice, c.Market.MaxPrice = true, 1, 100
		}
	})
	if creditsMode {
		installMarketLedger(e)
		e.pushTable(`{"version":"t2","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"welcomeGrant":20,"models":{"clip":2,"pets":1}}`)
	}
	pkg := pkgFiles(t, priv, "clip", "1", []byte("weights"))
	if r := e.do("POST", "/v1/admin/packages", adminKey, tarBytes(pkg), "Content-Type", "application/x-tar"); r.status != 201 {
		t.Fatalf("upload: %d %s", r.status, r.body)
	}
	owner := map[string]int64{"carol": e.mkAccount("carol").Owner, "fred": e.mkAccount("fred").Owner, "dave": e.owner("dave"), "sam": e.owner("sam")}

	models := phoneModels(t, digest(manifestSum(pkg)))
	e.chatNode(owner["carol"], "carol.phone", fakenode.Options{Models: models, HeartbeatEvery: 20 * time.Millisecond})
	e.chatNode(owner["dave"], "dave.pc", fakenode.Options{Models: phoneModels(t, "")})
	var phone int64
	for i := 0; len(e.srv.nodes.Snapshot()) < 2; i++ {
		if i == 300 {
			t.Fatal("dave.pc never connected")
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, n := range e.srv.nodes.Snapshot() {
		if n.Name == "carol.phone" {
			phone = n.KeyID
			if n.Models[0].ManifestSHA256 != models[0].ManifestSHA256 || n.Models[1].ManifestSHA256 != "" {
				t.Fatalf("the hub has %+v", n.Models)
			}
		}
	}
	for _, m := range []string{"clip", "pets"} {
		e.list("carol.phone", m, 1000, store.VisibilityMarket)
		e.list("dave.pc", m, 2000, store.VisibilityMarket)
	}
	g, err := e.st.CreateGroup(owner["carol"], "Family")
	if err == nil {
		err = e.st.InviteToGroup(owner["carol"], g.ID, "fred")
	}
	if err == nil {
		err = e.st.AnswerGroupInvite(owner["fred"], g.ID, true)
	}
	if err == nil {
		err = e.st.ShareNode(owner["carol"], g.ID, phone, []string{"*"})
	}
	if err != nil {
		t.Fatal(err)
	}
	e.grant(owner["sam"], "5")
	time.Sleep(60 * time.Millisecond) // the models of a heartbeat replace those of the hello

	var b strings.Builder
	people, keys := []string{"carol", "fred", "sam"}, map[string]string{}
	for _, who := range people {
		_, key, err := e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: who + "-app", Kind: store.KindClient, Owner: owner[who],
			Scopes: []string{"*"}, Reach: store.ReachMarket, Shared: who == "fred"})
		if err != nil {
			t.Fatal(err)
		}
		keys[who] = key
		p := &auth.Principal{Name: who, Kind: store.KindClient, Owner: owner[who], Reach: store.ReachMarket, Shared: who == "fred"}
		for _, m := range []string{"clip", "pets"} {
			os, err := e.srv.offers(buyer{p: p, pref: store.RoutingCheapest}, m, e.srv.nodes.Candidates(m))
			fmt.Fprintf(&b, "%s %s err=%v\n", who, m, err)
			for _, o := range os {
				fmt.Fprintf(&b, "  %s own=%v shared=%v quote=%s listed=%v prices=%v\n", o.node, o.own, o.shared, o.quote, o.listing != nil, o.prices)
			}
		}
		for _, path := range []string{"/v1/models", "/v1/nodes", "/v1/listings"} {
			r := e.do("GET", path, key, nil)
			fmt.Fprintf(&b, "%s %s %d %s\n", who, path, r.status, steady(t, r.body))
		}
	}
	for _, who := range people { // after the lists: a run's time changes their order; with credits a stranger's must be sealed
		r := e.do("POST", "/v1/models/clip/run", keys[who], jpegBytes(t))
		var a runAnswer
		_ = json.Unmarshal(r.body, &a)
		fmt.Fprintf(&b, "%s run %d by %s charged %v\n", who, r.status, a.ServedBy, a.Charged)
	}
	return strings.NewReplacer(e.aliasOf("carol.phone"), "ALIAS-PHONE", e.aliasOf("dave.pc"), "ALIAS-PC").Replace(b.String())
}

// steady is a JSON answer without what differs from one hub, or one second, to the next.
func steady(t *testing.T, body []byte) string {
	t.Helper()
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatalf("not JSON: %s", body)
	}
	var walk func(any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, in := range x {
				if strings.HasSuffix(k, "SecondsAgo") || strings.HasSuffix(k, "At") || k == "latencyMs" || k == "p50Ms" || k == "p50ms" {
					delete(x, k)
					continue
				}
				walk(in)
			}
		case []any:
			for _, in := range x {
				walk(in)
			}
		}
	}
	walk(v)
	out, _ := json.Marshal(v)
	return string(out)
}

// A phone that reports which signed package backs a picture model is listed, priced, offered and routed to exactly as
// one that does not. When the hub does not have that package, only strangers who would pay with credits lose the model.
func TestPhoneManifestDigest(t *testing.T) {
	for _, creditsMode := range []bool{false, true} {
		t.Run(fmt.Sprintf("credits=%v", creditsMode), func(t *testing.T) {
			today := phoneView(t, creditsMode, func(string) string { return "" })
			for _, want := range []string{"carol clip err=<nil>\n  carol.phone own=true", "  carol.phone own=true shared=true",
				"sam clip err=<nil>\n  carol.phone own=false", "sam pets err=<nil>\n  carol.phone own=false"} {
				if !strings.Contains(today, want) {
					t.Fatalf("no %q in:\n%s", want, today)
				}
			}
			if got := phoneView(t, creditsMode, func(stored string) string { return stored }); got != today {
				t.Errorf("digest in the store:\n%s\nwithout one:\n%s", got, today)
			}
			want := today
			if creditsMode {
				want = strings.NewReplacer(
					"sam clip err=<nil>\n  carol.phone own=false shared=false quote=1 listed=true prices=map[L:16 M:4 S:1]\n", "sam clip err=<nil>\n",
					`"location":"peer:ALIAS-PHONE","memoryMB":40,"name":"CLIP","nodes":["ALIAS-PHONE","ALIAS-PC"]`, `"location":"peer:ALIAS-PC","memoryMB":40,"name":"CLIP","nodes":["ALIAS-PC"]`,
					`{"models":["clip","pets"],"name":"ALIAS-PHONE"`, `{"models":["pets"],"name":"ALIAS-PHONE"`,
					`"model":"clip","node":"carol.phone","online"`, `"model":"clip","node":"carol.phone","notOffered":"Not offered for credits: the package on this device is not the one that this hub has as version 1.","online"`,
				).Replace(today)
			}
			if got := phoneView(t, creditsMode, func(string) string { return strings.Repeat("ab", 32) }); got != want {
				t.Errorf("digest unknown to the hub:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}
