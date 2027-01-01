// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/recipe"
	"kinherd.dev/hub/server/internal/signing"
	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/internal/trustupdate"
	"kinherd.dev/hub/server/seed"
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
	_, sum, _ := s.match(revokeDevice)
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
	if e.srv.keyRevoked(keepID) || e.srv.keyRevoked(oldID) || !e.srv.keys.Has(newKey.KeyID) {
		t.Fatalf("after u1: keep revoked %v, old revoked %v, new trusted %v", e.srv.keyRevoked(keepID), e.srv.keyRevoked(oldID), e.srv.keys.Has(newKey.KeyID))
	}
	if r := e.do("POST", "/v1/admin/trust", adminKey, trustDoc(t, 2, 1, nil, []string{oldID}, nw)); r.status != 201 {
		t.Fatalf("u2: %d %s", r.status, r.body)
	}

	if !e.srv.keyRevoked(oldID) || e.srv.keyRevoked(keepID) {
		t.Fatalf("revoked: old %v keep %v", e.srv.keyRevoked(oldID), e.srv.keyRevoked(keepID))
	}
	if r := e.do("GET", "/v1/packages/pkg-old/1/model.tflite", node, nil); r.status != 403 || !strings.Contains(string(r.body), "not signed by a publisher key this hub trusts") {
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
		if strings.HasPrefix(rs.ID, "pkg-") && rs.Revoked != (rs.ID == "pkg-old") {
			t.Errorf("recipe list: %s revoked=%v", rs.ID, rs.Revoked)
		}
	}
	b := login(t, e)
	if st, page, _ := b.get("/admin/packages"); st != 200 || strings.Count(page, "key not trusted") != 1 {
		t.Errorf("packages page: %d, flagged %d times", st, strings.Count(page, "key not trusted"))
	}
	if st, page, _ := b.get("/admin/recipes"); st != 200 || !strings.Contains(page, "key not trusted") {
		t.Errorf("recipes page: %d, not flagged", st)
	}
	// new uploads signed by the removed key are refused
	if r := e.do("POST", "/v1/admin/packages", adminKey, tarBytes(pkgFiles(t, oldPriv, "pkg-old2", "1", model))); r.status != 403 {
		t.Errorf("upload by a removed key: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/v1/admin/recipes", adminKey, signedRecipe(t, oldPriv, strings.ReplaceAll(revokeRecipe, "%ID%", "r2"))); r.status != 403 {
		t.Errorf("recipe by a removed key: %d %s", r.status, r.body)
	}

	if r := e.do("POST", "/v1/admin/releases/node-v0.1.0", adminKey, releaseTar(t, oldPriv, "node-v0.1.0", "0.1.0", false)); r.status != 403 {
		t.Errorf("release by a removed key: %d %s", r.status, r.body)
	}
	if pk := e.srv.keys.PublicKeys(); pk[oldID] != "" || pk[keepID] == "" { // install.sh's publisher keys
		t.Errorf("install.sh keys: %v", pk)
	}
	// the key the chain added is trusted by the hub too
	if r := e.do("POST", "/v1/admin/packages", adminKey, tarBytes(pkgFiles(t, newPriv, "pkg-new", "1", model))); r.status != 201 {
		t.Errorf("upload by the added key: %d %s", r.status, r.body)
	}

	// restarts with another configuration (cfgKeys is what New reads from it)
	restart := func(keys ...ed25519.PrivateKey) {
		e.srv.cfgKeys = map[string]ed25519.PublicKey{}
		for _, k := range keys {
			e.srv.cfgKeys[signing.KeyID(k.Public().(ed25519.PublicKey))] = k.Public().(ed25519.PublicKey)
		}
		e.srv.refreshTrust()
	}
	restart(oldPriv) // keep dropped from the configuration: untrusted at once
	if !e.srv.keyRevoked(keepID) || !e.srv.keyRevoked(oldID) || get("pkg-keep") != 403 || matchedIDs(e.srv) != "" {
		t.Errorf("after the config change: keep %v old %v get %d match %q", e.srv.keyRevoked(keepID), e.srv.keyRevoked(oldID), get("pkg-keep"), matchedIDs(e.srv))
	}
	restart(oldPriv, keepPriv) // back: trusted again; the key the chain removed stays removed
	if e.srv.keyRevoked(keepID) || !e.srv.keyRevoked(oldID) || get("pkg-keep") != 200 || !e.srv.keys.Has(newKey.KeyID) {
		t.Errorf("after restoring: keep %v old %v new %v", e.srv.keyRevoked(keepID), e.srv.keyRevoked(oldID), e.srv.keys.Has(newKey.KeyID))
	}
	// a chain-added key that was configured and then removed from the configuration: the chain does not bring it back
	restart(oldPriv, keepPriv, newPriv)
	restart(oldPriv, keepPriv)
	if e.srv.keys.Has(newKey.KeyID) {
		t.Error("a key removed from the configuration is trusted again through the chain")
	}

	// the publisher-keys.json record is only for messages: deleting or corrupting it changes nothing
	path := revocationsPath(e.cfg.DataDir)
	_ = os.Remove(path)
	restart(oldPriv, keepPriv)
	if e.srv.keys.Has(oldID) || e.srv.keys.Has(newKey.KeyID) || !e.srv.keys.Has(keepID) {
		t.Errorf("without the record: %v", e.srv.keys.IDs())
	}
	_ = os.WriteFile(path, []byte("{not json"), 0o600)
	restart(oldPriv, keepPriv)
	if e.srv.keys.Has(oldID) || !e.srv.keys.Has(keepID) {
		t.Errorf("with a corrupt record: %v", e.srv.keys.IDs())
	}
	if b, err := os.ReadFile(path + ".bad"); err != nil || string(b) != "{not json" {
		t.Errorf("corrupt record not kept aside: %v %q", err, b)
	}
}

// A stored update that does not parse fails closed: removals still apply, nothing added from it on is trusted,
// and the admin API reports it. An unreadable record of configured keys trusts no chain-added key.
func TestTrustChainFailsClosed(t *testing.T) {
	oldPriv, trustOld := publisher(t)
	keepPriv, trustKeep := publisher(t)
	e := newEnv(t, func(c *config.Config) { trustOld(c); trustKeep(c) })
	oldID, keepID := signing.KeyID(oldPriv.Public().(ed25519.PublicKey)), signing.KeyID(keepPriv.Public().(ed25519.PublicKey))
	aPub, _, _ := signing.GenerateKey()
	bPub, _, _ := signing.GenerateKey()
	key := func(p ed25519.PublicKey) trustupdate.Key {
		return trustupdate.Key{KeyID: signing.KeyID(p), PublicKey: signing.EncodePublic(p)}
	}
	old := []byte(signing.EncodePrivate(oldPriv))
	if r := e.do("POST", "/v1/admin/trust", adminKey, trustDoc(t, 1, 0, []trustupdate.Key{key(aPub)}, nil, old)); r.status != 201 {
		t.Fatalf("u1: %d %s", r.status, r.body)
	}
	if !e.srv.keys.Has(signing.KeyID(aPub)) {
		t.Fatal("chain-added key not trusted")
	}
	// rows written behind the hub's back: 2 is corrupt, 3 removes the old key and adds another
	if err := e.st.AddTrustUpdate(store.TrustUpdate{Serial: 2, Prev: 1, Doc: "{corrupt"}); err != nil {
		t.Fatal(err)
	}
	u3 := trustDoc(t, 3, 2, []trustupdate.Key{key(bPub)}, []string{oldID}, old)
	if err := e.st.AddTrustUpdate(store.TrustUpdate{Serial: 3, Prev: 2, Doc: string(u3)}); err != nil {
		t.Fatal(err)
	}
	e.srv.refreshTrust()
	if e.srv.keys.Has(oldID) || e.srv.keys.Has(signing.KeyID(bPub)) || !e.srv.keys.Has(keepID) || !e.srv.keys.Has(signing.KeyID(aPub)) {
		t.Errorf("trusted with a corrupt row: %v", e.srv.keys.IDs())
	}
	if r := e.do("GET", "/v1/admin/trust", adminKey, nil); !strings.Contains(string(r.body), `"chainError"`) {
		t.Errorf("admin trust does not report the corrupt row: %s", r.body)
	}
	// the record of configured keys is unreadable: chain-added keys are not trusted
	if err := e.st.SetMeta(metaConfigured, "{bad"); err != nil {
		t.Fatal(err)
	}
	e.srv.refreshTrust()
	if e.srv.keys.Has(signing.KeyID(aPub)) || !e.srv.keys.Has(keepID) {
		t.Errorf("trusted with an unreadable record: %v", e.srv.keys.IDs())
	}
}

// trustSeedKeys makes the hub trust the keys that sign the embedded seed recipes.
func trustSeedKeys(c *config.Config) {
	for _, b := range seed.SeedKeys() {
		if k, err := signing.ParsePublic(b); err == nil {
			c.PublisherKeys = append(c.PublisherKeys, k)
		}
	}
}

// A stored update counts only if keys trusted at that point signed it: one written behind the hub's back, signed
// by a key the chain never trusted, adds nothing, and the hub refuses further updates until the chain is fixed.
func TestStoredUpdateSignedByUntrustedKeyAddsNothing(t *testing.T) {
	oldPriv, trustOld := publisher(t)
	e := newEnv(t, trustOld)
	_, strayPriv, _ := signing.GenerateKey()
	xPub, _, _ := signing.GenerateKey()
	x := trustupdate.Key{KeyID: signing.KeyID(xPub), PublicKey: signing.EncodePublic(xPub)}
	u1 := trustDoc(t, 1, 0, []trustupdate.Key{x}, nil, []byte(signing.EncodePrivate(strayPriv)))
	if err := e.st.AddTrustUpdate(store.TrustUpdate{Serial: 1, Prev: 0, Doc: string(u1)}); err != nil {
		t.Fatal(err)
	}
	e.srv.refreshTrust()
	if e.srv.keys.Has(x.KeyID) || !e.srv.keys.Has(signing.KeyID(oldPriv.Public().(ed25519.PublicKey))) {
		t.Fatalf("trusted after a forged row: %v", e.srv.keys.IDs())
	}
	if e.srv.trustChainError() == "" {
		t.Error("forged row not reported")
	}
	yPub, _, _ := signing.GenerateKey()
	y := trustupdate.Key{KeyID: signing.KeyID(yPub), PublicKey: signing.EncodePublic(yPub)}
	if r := e.do("POST", "/v1/admin/trust", adminKey, trustDoc(t, 2, 1, []trustupdate.Key{y}, nil, []byte(signing.EncodePrivate(oldPriv)))); r.status == 201 {
		t.Errorf("update accepted on a broken chain: %s", r.body)
	}
}

// Uploads are checked as a node applies them: with threshold 2, one trusted signature is refused.
func TestTrustUploadThreshold(t *testing.T) {
	aPriv, trustA := publisher(t)
	bPriv, trustB := publisher(t)
	e := newEnv(t, func(c *config.Config) { trustA(c); trustB(c) })
	a, b := []byte(signing.EncodePrivate(aPriv)), []byte(signing.EncodePrivate(bPriv))
	cPub, _, _ := signing.GenerateKey()
	c := trustupdate.Key{KeyID: signing.KeyID(cPub), PublicKey: signing.EncodePublic(cPub)}
	doc := trustupdate.New(1, 0, time.Now().Add(-time.Minute), time.Now().Add(24*time.Hour), []trustupdate.Key{c}, nil, 2, "t")
	priv, _ := signing.ParsePrivate(string(a))
	_, _ = trustupdate.Sign(doc, priv)
	u1, _ := signing.Canonical(doc)
	if r := e.do("POST", "/v1/admin/trust", adminKey, u1); r.status != 201 {
		t.Fatalf("u1: %d %s", r.status, r.body)
	}
	dPub, _, _ := signing.GenerateKey()
	d := trustupdate.Key{KeyID: signing.KeyID(dPub), PublicKey: signing.EncodePublic(dPub)}
	if r := e.do("POST", "/v1/admin/trust", adminKey, trustDoc(t, 2, 1, []trustupdate.Key{d}, nil, a)); r.status != 403 {
		t.Errorf("one signature under threshold 2: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/v1/admin/trust", adminKey, trustDoc(t, 2, 1, []trustupdate.Key{d}, nil, a, b)); r.status != 201 {
		t.Errorf("two signatures: %d %s", r.status, r.body)
	}
	if !e.srv.keys.Has(d.KeyID) || !e.srv.keys.Has(c.KeyID) {
		t.Errorf("keys: %v", e.srv.keys.IDs())
	}
}
