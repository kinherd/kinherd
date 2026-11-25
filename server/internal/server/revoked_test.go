// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"sort"
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/recipe"
	"kinherd.dev/hub/server/internal/signing"
	"kinherd.dev/hub/server/internal/trustupdate"
)

const revokeRecipe = `schema: 1
id: %ID%
version: 1
title: test
match: {manufacturer: TCL, model: Smart TV Pro, soc: [mt5879], os: {android: ">=14", sdk: ">=34"}, abi: [armeabi-v7a], minRamMB: 2000}
node: {adapter: android, flavor: nnapi, config: {listen: false}}
models: [{id: %ID%, version: "1"}]
author: test
`

var revokeDevice = recipe.Device{Manufacturer: "TCL", Model: "Smart TV Pro", SoC: "mt5879", OS: "android", OSVersion: "14", SDKInt: 34,
	ABI: []string{"armeabi-v7a"}, RAMMB: 4000}

func matchedIDs(s *Server) string {
	_, sum := s.match(revokeDevice)
	var ids []string
	for _, m := range sum {
		if strings.HasPrefix(m.ID, "pkg-") { // the test's recipes, not the seeded ones
			ids = append(ids, m.ID)
		}
	}
	sort.Strings(ids)
	return strings.Join(ids, ",")
}

// A trust update that removes a publisher key: the hub stops offering what that key signed (downloads refused,
// recipes not pushed, uploads refused) and flags it in the admin lists; what a still-trusted key signed is untouched.
// Removing a key from the configuration does the same.
func TestRemovedPublisherKeyIsNotOffered(t *testing.T) {
	oldPriv, trustOld := publisher(t)
	keepPriv, trustKeep := publisher(t)
	e := newEnv(t, func(c *config.Config) { trustOld(c); trustKeep(c) })
	oldID, keepID := signing.KeyID(oldPriv.Public().(ed25519.PublicKey)), signing.KeyID(keepPriv.Public().(ed25519.PublicKey))
	model := bytes.Repeat([]byte("m"), 100)
	for id, priv := range map[string]ed25519.PrivateKey{"pkg-old": oldPriv, "pkg-keep": keepPriv} {
		if r := e.do("POST", "/v1/admin/packages", adminKey, tarBytes(pkgFiles(t, priv, id, "1", model))); r.status != 201 {
			t.Fatalf("upload %s: %d %s", id, r.status, r.body)
		}
		if r := e.do("POST", "/v1/admin/recipes", adminKey, signedRecipe(t, priv, strings.ReplaceAll(revokeRecipe, "%ID%", id))); r.status != 201 {
			t.Fatalf("recipe %s: %d %s", id, r.status, r.body)
		}
	}
	node := e.key("pi", "node", nil, 0)
	get := func(id string) int { return e.do("GET", "/v1/packages/"+id+"/1/model.tflite", node, nil).status }
	if get("pkg-old") != 200 || get("pkg-keep") != 200 || matchedIDs(e.srv) != "pkg-keep,pkg-old" {
		t.Fatalf("before: %d %d %s", get("pkg-old"), get("pkg-keep"), matchedIDs(e.srv))
	}

	// rotate: update 1 (by the old key) adds a new key, update 2 (by the new key) removes the old one
	newPub, newPriv, _ := signing.GenerateKey()
	newKey := trustupdate.Key{KeyID: signing.KeyID(newPub), PublicKey: signing.EncodePublic(newPub)}
	old, nw := []byte(signing.EncodePrivate(oldPriv)), []byte(signing.EncodePrivate(newPriv))
	if r := e.do("POST", "/v1/admin/trust", adminKey, trustDoc(t, 1, 0, []trustupdate.Key{newKey}, nil, old)); r.status != 201 {
		t.Fatalf("u1: %d %s", r.status, r.body)
	}
	if !e.srv.keyRevoked(keepID) && e.srv.keyRevoked(oldID) {
		t.Fatal("adding a key revoked one")
	}
	if r := e.do("POST", "/v1/admin/trust", adminKey, trustDoc(t, 2, 1, nil, []string{oldID}, nw)); r.status != 201 {
		t.Fatalf("u2: %d %s", r.status, r.body)
	}

	if !e.srv.keyRevoked(oldID) || e.srv.keyRevoked(keepID) {
		t.Fatalf("revoked: old %v keep %v", e.srv.keyRevoked(oldID), e.srv.keyRevoked(keepID))
	}
	if r := e.do("GET", "/v1/packages/pkg-old/1/model.tflite", node, nil); r.status != 403 || !strings.Contains(string(r.body), "no longer trusts") {
		t.Errorf("download of a removed key's package: %d %s", r.status, r.body)
	}
	if get("pkg-keep") != 200 {
		t.Errorf("download of a still-trusted package: %d", get("pkg-keep"))
	}
	if got := matchedIDs(e.srv); got != "pkg-keep" {
		t.Errorf("recipes offered = %s", got)
	}
	r := e.do("GET", "/v1/packages", adminKey, nil)
	var list struct {
		Packages []struct {
			ID      string
			Revoked bool
		}
	}
	_ = json.Unmarshal(r.body, &list)
	if len(list.Packages) != 2 {
		t.Fatalf("admin list (packages are kept): %s", r.body)
	}
	for _, p := range list.Packages {
		if p.Revoked != (p.ID == "pkg-old") {
			t.Errorf("admin list: %s revoked=%v", p.ID, p.Revoked)
		}
	}
	for _, rs := range e.srv.recipeSummaries() {
		if rs.Revoked != (rs.ID == "pkg-old") {
			t.Errorf("recipe list: %s revoked=%v", rs.ID, rs.Revoked)
		}
	}
	b := login(t, e)
	if st, page, _ := b.get("/admin/packages"); st != 200 || strings.Count(page, "key removed") != 1 {
		t.Errorf("packages page: %d, flagged %d times", st, strings.Count(page, "key removed"))
	}
	if st, page, _ := b.get("/admin/recipes"); st != 200 || strings.Count(page, "key removed") != 1 {
		t.Errorf("recipes page: %d, flagged %d times", st, strings.Count(page, "key removed"))
	}
	// new uploads signed by the removed key are refused
	if r := e.do("POST", "/v1/admin/packages", adminKey, tarBytes(pkgFiles(t, oldPriv, "pkg-old2", "1", model))); r.status != 403 {
		t.Errorf("upload by a removed key: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/v1/admin/recipes", adminKey, signedRecipe(t, oldPriv, strings.ReplaceAll(revokeRecipe, "%ID%", "r2"))); r.status != 403 {
		t.Errorf("recipe by a removed key: %d %s", r.status, r.body)
	}

	// the configuration drops the other key (as a restart with new publisher keys would): it is revoked too
	e.srv.keys = signing.NewKeyring(oldPriv.Public().(ed25519.PublicKey))
	e.srv.refreshRevoked()
	if !e.srv.keyRevoked(keepID) || !e.srv.keyRevoked(oldID) || get("pkg-keep") != 403 || matchedIDs(e.srv) != "" {
		t.Errorf("after the config change: keep %v old %v get %d match %q", e.srv.keyRevoked(keepID), e.srv.keyRevoked(oldID), get("pkg-keep"), matchedIDs(e.srv))
	}
	// and trusted again when it comes back; the key the chain removed stays removed
	e.srv.keys = signing.NewKeyring(oldPriv.Public().(ed25519.PublicKey), keepPriv.Public().(ed25519.PublicKey))
	e.srv.refreshRevoked()
	if e.srv.keyRevoked(keepID) || !e.srv.keyRevoked(oldID) || get("pkg-keep") != 200 {
		t.Errorf("after restoring: keep %v old %v", e.srv.keyRevoked(keepID), e.srv.keyRevoked(oldID))
	}
}
