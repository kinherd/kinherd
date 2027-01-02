// SPDX-License-Identifier: Apache-2.0

package server

import (
	"reflect"
	"testing"

	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/nodes"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

// An offer says the same about a device with and without credits.
func TestOfferOfADevice(t *testing.T) {
	e, _ := marketCreditsEnv(t, nil)
	carol := e.owner("carol")
	k, _, err := e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: "carol.tv", Kind: store.KindNode, Owner: carol})
	if err != nil {
		t.Fatal(err)
	}
	c := nodes.Candidate{Name: "carol.tv", KeyID: k.ID, Rank: 3, Model: protocol.Model{ID: "stub-embed", Version: "1"}, LatencyMS: 12,
		LAN: true, SealAlias: true, SealedOthers: true}
	want := offer{node: "carol.tv", seller: carol, keyID: k.ID, rank: 3, modelInfo: c.Model, latency: 12, lan: true, sealAlias: true, sealedOthers: true,
		own: true, named: true}
	b := buyer{p: &auth.Principal{Name: "carol-app", Kind: store.KindClient, Owner: carol}}
	for _, mode := range []bool{false, true} {
		e.srv.cfg.Market.PriceTable = mode
		os, f := e.srv.offers(b, "stub-embed", []nodes.Candidate{c})
		if f != nil || len(os) != 1 {
			t.Fatalf("credits %v: %v %v", mode, os, f)
		}
		os[0].tier = 0
		if !reflect.DeepEqual(os[0], want) {
			t.Errorf("credits %v: %+v, want %+v", mode, os[0], want)
		}
	}
}
