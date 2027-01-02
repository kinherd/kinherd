// SPDX-License-Identifier: Apache-2.0

package server

import (
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

// A key that reaches no model learns why, from itself and its owner's devices only.
func TestWhyNoModels(t *testing.T) {
	e, _ := marketCreditsEnv(t, nil)
	bob, carol := e.owner("bob"), e.owner("carol")
	e.sealedNode(carol, "carol.tv", fakenode.Options{}) // private: nobody else learns of it
	own, market := e.reachKey("bob-own", store.KindClient, bob, store.ReachOwn), e.ownerKey("bob-market", store.KindClient, bob)
	narrow := e.reachKey("bob-narrow", store.KindClient, bob, store.ReachOwn, "other-*")
	want := func(who, key, why string) {
		t.Helper()
		p := e.srv.auth.Authenticate(key)
		if p == nil {
			t.Fatalf("%s: no such key", who)
		}
		if got := e.srv.whyNoModels(p); got != why {
			t.Errorf("%s: %q, want %q", who, got, why)
		}
		elsewhere, none := e.srv.noModelFor(p, "stub-embed"), e.srv.noModelFor(p, "no-such-model")
		if strings.Replace(elsewhere, "stub-embed", "no-such-model", 1) != none {
			t.Errorf("%s: a private model of another account is told from one that does not exist: %q, %q", who, elsewhere, none)
		}
		answer := noModel("no-such-model")
		if why != "" {
			answer += ". It can use none now: " + why
		}
		if none != answer {
			t.Errorf("%s: the answer is %q", who, none)
		}
	}
	const off = `, and the switch "May use other accounts' devices" is off for this key`
	want("switch off, no device", own, "none of your own devices is connected"+off)
	want("switch on, no device", market, "none of your own devices is connected, and other accounts' devices offer none to this key now")
	want("admin", adminKey, "")

	e.sealedNode(bob, "bob.tv", fakenode.Options{Models: []protocol.Model{}})
	want("switch off, a device without a model", own, "none of your own devices offers a model this key may use now"+off)

	e.sealedNode(bob, "bob.pc", fakenode.Options{Models: []protocol.Model{{ID: "bobs", Version: "1", Task: "image-embedding", Backend: "stub-cpu", State: "loaded"}}})
	want("a device with a model", own, "")
	want("the model is not in the key's scopes", narrow, "none of your own devices offers a model this key may use now"+off)
}

func TestWhyNoModelsNamesNoSwitchWithoutCredits(t *testing.T) {
	e := newEnv(t, nil)
	p := e.srv.auth.Authenticate(e.reachKey("bob", store.KindClient, e.owner("bob"), store.ReachOwn))
	if got := e.srv.whyNoModels(p); got != "none of your own devices is connected" {
		t.Errorf("%q", got)
	}
}

func TestWhyNoModelsNamesThePage(t *testing.T) {
	e, _ := creditsUIEnv(t, nil)
	_, alice := creditsUser(e, "alice")
	p := e.srv.auth.Authenticate(e.reachKey("alice.app", store.KindClient, alice, store.ReachOwn))
	if got := e.srv.whyNoModels(p); !strings.HasSuffix(got, "; the page Credits of your account turns it on") {
		t.Errorf("%q", got)
	}
}

// Over the API, a model that another account keeps to itself is answered like one that does not exist.
func TestPrivateModelElsewhereLooksMissing(t *testing.T) {
	e, _ := marketCreditsEnv(t, func(c *config.Config) { c.Hosted = true })
	bob, carol := e.owner("bob"), e.owner("carol")
	job, _ := e.sealedNode(carol, "carol.tv", fakenode.Options{})
	for who, key := range map[string]string{"switch off": e.reachKey("bob-own", store.KindClient, bob, store.ReachOwn), "switch on": e.ownerKey("bob-market", store.KindClient, bob)} {
		for what, ask := range map[string]func(model string) resp{
			"model": func(m string) resp { return e.do("GET", "/v1/models/"+m, key, nil) },
			"keys":  func(m string) resp { return e.do("GET", "/v1/sealing/keys?model="+m, key, nil) },
			"route": func(m string) resp { return e.do("POST", "/v1/route", key, []byte(`{"model":"`+m+`"}`)) },
			"run":   func(m string) resp { r, _ := e.sealedRunOnly(key, m, "carol.tv", job, 10); return r },
		} {
			elsewhere, none := ask("stub-embed"), ask("no-such-model")
			if none.status != 404 || elsewhere.status != 404 || strings.Replace(string(elsewhere.body), "stub-embed", "no-such-model", 1) != string(none.body) {
				t.Errorf("%s, %s: %d %s and %d %s", who, what, elsewhere.status, elsewhere.body, none.status, none.body)
			}
		}
	}
}
