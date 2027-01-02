// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

// helloApp037 is the hello that the Android app 0.3.7 sends, for a phone with the model %s (NodeProtocol.hello, NodeDevice.json
// and OwnerProtections.protocolJson of that version): nothing in it names the package.
const helloApp037 = `{"type":"hello","name":"pixel","appVersion":"0.3.7-litert2",
 "models":[{"id":"%s","version":"1","task":"image-embedding","backend":"litert-gpu","state":"loaded","name":"CLIP","memoryMB":700,
   "input":"image 224 clip-two-view NCHW float32","output":"embedding 768"}],
 "device":{"manufacturer":"Google","model":"Pixel 7 Pro","soc":"Google Tensor G2","os":"Android 16 (API 36)","ramMB":11683,
   "accelerators":["gpu","npu","cpu"],"abi":["arm64-v8a"],"osVersion":"16","sdkInt":36,"cpus":8},
 "protections":{"requireCharging":true,"requireIdle":true,"idleMinutes":5,"screenOff":true,"allowMetered":false,"serving":true,"maxThermal":"moderate"},
 "features":["chat-stream","cancel","seal-alias","per-buyer-keys","revocations"]}`

func appHello(t *testing.T, model string) fakenode.Options {
	t.Helper()
	var h protocol.Hello
	if err := json.Unmarshal(fmt.Appendf(nil, helloApp037, model), &h); err != nil {
		t.Fatal(err)
	}
	return fakenode.Options{AppVersion: h.AppVersion, Models: h.Models, Device: h.Device, Protections: h.Protections, Features: h.Features}
}

func computerHello(os, model string) fakenode.Options {
	return fakenode.Options{Device: protocol.Device{Manufacturer: "Example", Model: "PC", OS: os}, Features: []string{protocol.FeatureSealAlias},
		Models: []protocol.Model{{ID: model, Version: "1", Task: "image-embedding", State: "loaded"}}}
}

// Accounts that do not know a device buy only the hub's own packages on it, everywhere the same, and its owner reads why
// not. Its owner and the owner's groups keep every model.
func TestOnlyOurPackagesForStrangers(t *testing.T) {
	const (
		unsigned = "Not offered for credits: this model was not loaded from a signed package, or the node is older than version 0.3.2."
		unnamed  = "Not offered for credits: the app on this device does not say which signed package it runs."
		other    = "Not offered for credits: the package on this device is not the one that this hub has as version 1."
		missing  = "Not offered for credits: this hub has no package of version 7 of this model, so it cannot check what the device runs."
	)
	cases := []struct {
		name   string
		hello  func(t *testing.T, model string) fakenode.Options
		change func(m *protocol.Model, digest string)
		why    [2]string // without the setting, and with it
	}{
		{"app-037", appHello, nil, [2]string{"", unnamed}},
		{"app-next", appHello, func(m *protocol.Model, d string) { m.ManifestSHA256 = d }, [2]string{}},
		{"app-wrong", appHello, func(m *protocol.Model, _ string) { m.ManifestSHA256 = strings.Repeat("0", 64) }, [2]string{other, other}},
		{"app-v7", appHello, func(m *protocol.Model, d string) { m.Version, m.ManifestSHA256 = "7", d }, [2]string{missing, missing}},
		{"app-v7-unnamed", appHello, func(m *protocol.Model, _ string) { m.Version = "7" }, [2]string{"", unnamed}},
		{"linux", linuxHello, func(m *protocol.Model, d string) { m.ManifestSHA256 = d }, [2]string{}},
		{"linux-folder", linuxHello, nil, [2]string{unsigned, unsigned}},
		{"linux-local", linuxHello, func(m *protocol.Model, d string) { m.Local, m.ManifestSHA256 = true, d }, [2]string{unsigned, unsigned}},
		{"linux-wrong", linuxHello, func(m *protocol.Model, _ string) { m.ManifestSHA256 = strings.Repeat("0", 64) }, [2]string{other, other}},
		{"mac-folder", macHello, nil, [2]string{unsigned, unsigned}},
	}
	for stage, strict := range []bool{false, true} {
		t.Run(fmt.Sprintf("requirePackageDigest=%v", strict), func(t *testing.T) {
			priv, trust := publisher(t)
			f := newFriends(t, trust, func(c *config.Config) { c.Market.RequirePackageDigest = strict })
			prices := map[string]int{}
			for _, c := range cases {
				prices[c.name] = 2
			}
			table, _ := json.Marshal(map[string]any{"version": "t2", "sizeMultipliers": map[string]int{"S": 1, "M": 4, "L": 16}, "maxPrice": 100, "models": prices})
			f.pushTable(string(table))
			now := time.Now().UTC().Truncate(time.Second)
			if r := f.do("POST", "/v1/admin/revocations", adminKey, revDoc(t, priv, 1, now, now.Add(24*time.Hour), nil, nil)); r.status != 201 {
				t.Fatalf("revocations: %d %s", r.status, r.body)
			}
			carol := f.owner("carol")
			stranger := f.ownerKey("carol-app", store.KindClient, carol)
			f.grant(carol, "100")
			own := f.ownerKey("bob-app", store.KindClient, f.bob)
			for _, c := range cases {
				files := pkgFiles(t, priv, c.name, "1", []byte(c.name))
				if r := f.do("POST", "/v1/admin/packages", adminKey, tarBytes(files), "Content-Type", "application/x-tar"); r.status != 201 {
					t.Fatalf("upload: %d %s", r.status, r.body)
				}
				o := c.hello(t, c.name)
				o.Features = append(o.Features, protocol.FeatureRevocations)
				if c.change != nil {
					c.change(&o.Models[0], manifestSum(files))
				}
				f.shareWithAlice(f.device(f.bob, "bob."+c.name, true, o), c.name)
				f.share("bob."+c.name, c.name)
			}
			market := map[string]bool{}
			for _, row := range f.srv.marketRows() {
				market[row.Model] = true
			}
			ls, _ := f.st.MarketListings()
			sale := map[string]bool{} // what the overview of an account says
			for _, l := range f.srv.forSale(ls) {
				sale[l.Model] = true
			}
			listed := func(path, key string) string { return string(f.do("GET", path, key, nil).body) }
			pricePage, models, nodes := listed("/public/market", ""), listed("/v1/models", stranger), listed("/v1/nodes", stranger)
			var api struct {
				Listings []struct{ Model, NotOffered string }
			}
			if err := json.Unmarshal(f.do("GET", "/v1/listings", own, nil).body, &api); err != nil {
				t.Fatal(err)
			}
			notOffered := map[string]string{}
			for _, l := range api.Listings {
				notOffered[l.Model] = l.NotOffered
			}
			_, page := f.browsers["bob"].get("/account/credits")
			for _, c := range cases {
				why := c.why[stage]
				want := why == ""
				st, ks, r := f.sealingKeys(stranger, c.name)
				run, _ := f.sealedRunOnly(stranger, c.name, "bob."+c.name, f.jobs["bob."+c.name], 10)
				for where, got := range map[string]bool{
					"the key list":     st == 200 && len(ks) == 1 && ks[0].Price["credits"] != nil,
					"the market":       market[c.name],
					"the overview":     sale[c.name],
					"the price page":   strings.Contains(pricePage, ">"+c.name+"<"),
					"GET /v1/models":   strings.Contains(models, `"`+c.name+`"`),
					"GET one model":    f.do("GET", "/v1/models/"+c.name, stranger, nil).status == 200,
					"GET /v1/nodes":    strings.Contains(nodes, `"`+c.name+`"`),
					"a run reaches it": run.status == 200 || f.hits["bob."+c.name].Load() > 0,
				} {
					if where == "a run reaches it" && want {
						continue // it needs the alias: alias_test.go
					}
					if got != want {
						t.Errorf("%s: %s offers it to a stranger: %v, want %v (%d %s)", c.name, where, got, want, st, r.body)
					}
				}
				if _, ks, r := f.sealingKeys(f.keys["alice"], c.name); len(ks) != 1 || ks[0].Price["shared"] != true {
					t.Errorf("%s: a friend gets %s", c.name, r.body)
				}
				if _, ks, r := f.sealingKeys(own, c.name); len(ks) != 1 || ks[0].Price["own"] != true {
					t.Errorf("%s: the owner gets %s", c.name, r.body)
				}
				if notOffered[c.name] != why {
					t.Errorf("%s: GET /v1/listings says %q, want %q", c.name, notOffered[c.name], why)
				}
				block := text(blockOf(t, page, shareBlock(keyIDOf(t, f.env, "bob."+c.name), c.name)))
				state := "Shared now"
				if why != "" {
					state = "Shared, not offered"
				}
				if !strings.Contains(block, state) || !strings.Contains(block, why) || why == "" && strings.Contains(block, "Not offered") {
					t.Errorf("%s: the page says %q, want %q", c.name, block, why)
				}
			}
		})
	}
}

func linuxHello(_ *testing.T, model string) fakenode.Options {
	return computerHello("Linux 6.8.0 (Ubuntu 24.04.1 LTS)", model)
}

func macHello(_ *testing.T, model string) fakenode.Options {
	return computerHello("macOS 15.3.1", model)
}

// A device that the buyer knows from a group keeps selling a model that is no package of the hub's, as before.
func TestKnownDevicesSellAnyPackage(t *testing.T) {
	f := newFriends(t, func(c *config.Config) { c.Market.RequirePackageDigest = true })
	o := linuxHello(t, "stub-embed")
	o.Features = nil
	f.shareWithAlice(f.device(f.bob, "bob.pc", false, o), "another")
	if got := f.listed("alice"); got != "bob.pc" {
		t.Errorf("the key list: %q", got)
	}
	if r, m := f.good("alice", "bob.pc"); r.status != 200 || m["charged"] != 1.0 {
		t.Errorf("a run: %d %s", r.status, r.body)
	}
	if r := f.do("GET", "/v1/nodes", f.keys["alice"], nil); !strings.Contains(string(r.body), "stub-embed") {
		t.Errorf("GET /v1/nodes: %s", r.body)
	}
	if rows := f.srv.marketRows(); len(rows) != 0 {
		t.Errorf("the public market: %+v", rows)
	}
}

// The owner of a device that rests for everybody reads it.
func TestOwnerReadsThatADeviceRests(t *testing.T) {
	f := newFriends(t)
	id := f.device(f.bob, "bob.pi", false, fakenode.Options{})
	note := func(buyer int64) {
		for range restDeviceRuns {
			f.srv.mcache.rests.note(buyer, id, sideDevice, restWindow, time.Now())
		}
	}
	block := func() string {
		_, page := f.browsers["bob"].get("/account/credits")
		b := blockOf(t, page, shareBlock(id, "stub-embed"))
		// account.js writes this when the switch is used
		if got := text(b); strings.Contains(got, "Shared, not offered") != strings.Contains(b, `data-shared="Shared, not offered"`) ||
			strings.Contains(got, "Shared now") != strings.Contains(b, `data-shared="Shared now"`) {
			t.Errorf("the switch: %s", b)
		}
		return text(b)
	}
	note(1001)
	if got := block(); !strings.Contains(got, "Shared now") || strings.Contains(got, "Not offered") {
		t.Errorf("one buyer: %q", got)
	}
	note(1002)
	const why = "Others cannot use it for credits for another 10 minutes: this device did not answer requests of several accounts, or not in a readable way. This ends by itself."
	if got := block(); !strings.Contains(got, "Shared, not offered") || !strings.Contains(got, why) {
		t.Errorf("two buyers: %q", got)
	}
	if r := f.do("GET", "/v1/listings", f.ownerKey("bob-app", store.KindClient, f.bob), nil); !strings.Contains(string(r.body), why) {
		t.Errorf("GET /v1/listings: %s", r.body)
	}
}
