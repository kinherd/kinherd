// SPDX-License-Identifier: Apache-2.0

package server

import (
	"crypto/ed25519"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/signing"
	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/internal/trustupdate"
)

func pubOf(p ed25519.PrivateKey) ed25519.PublicKey { return p.Public().(ed25519.PublicKey) }

func keyOf(p ed25519.PublicKey) trustupdate.Key {
	return trustupdate.Key{KeyID: signing.KeyID(p), PublicKey: signing.EncodePublic(p)}
}

// restartWith stands in for a restart with these configured keys (cfgKeys is what New reads from the config).
func restartWith(e *env, keys ...ed25519.PublicKey) {
	e.srv.cfgKeys = map[string]ed25519.PublicKey{}
	for _, k := range keys {
		e.srv.cfgKeys[signing.KeyID(k)] = k
	}
	e.srv.refreshTrust()
}

// A stored release whose key is removed at runtime is no longer served on any path, without a restart: by a trust
// update, and by a configuration change.
func TestReleaseNotServedAfterKeyRemoval(t *testing.T) {
	paths := []string{"/updates/manifest.json", "/downloads/node-v0.1.0/release.json", "/downloads/node-v0.1.0/app-litert2-release.apk", "/install.sh"}
	for _, how := range []string{"trust update", "config"} {
		t.Run(how, func(t *testing.T) {
			keepPriv, trustKeep := publisher(t)
			e, priv := releaseEnv(t, trustKeep)
			if r := e.do("POST", "/v1/admin/releases/node-v0.1.0", adminKey, releaseTar(t, priv, "node-v0.1.0", "0.1.0", false)); r.status != 201 {
				t.Fatalf("upload: %d %s", r.status, r.body)
			}
			for _, p := range paths {
				if r := e.do("GET", p, "", nil); r.status != 200 {
					t.Fatalf("%s before: %d", p, r.status)
				}
			}
			relID := signing.KeyID(pubOf(priv))
			if how == "trust update" {
				if r := e.do("POST", "/v1/admin/trust", adminKey, trustDoc(t, 1, 0, nil, []string{relID}, []byte(signing.EncodePrivate(priv)))); r.status != 201 {
					t.Fatalf("removing update: %d %s", r.status, r.body)
				}
			} else {
				restartWith(e, pubOf(keepPriv))
			}
			for _, p := range paths {
				if r := e.do("GET", p, "", nil); r.status == 200 {
					t.Errorf("%s still served after the key was removed (%s)", p, how)
				}
			}
			if r := e.do("GET", "/install.sh", "", nil); strings.Contains(string(r.body), relID) {
				t.Error("install.sh names the removed key")
			}
		})
	}
}

// The chain replays from the keys configured now: an update signed by a key that was configured once (and is in
// the record) but is not any more does not count, and nothing it adds is trusted.
func TestReplayStartsFromConfiguredKeysOnly(t *testing.T) {
	aPriv, trustA := publisher(t)
	xPriv, trustX := publisher(t)
	e := newEnv(t, func(c *config.Config) { trustA(c); trustX(c) })
	yPub, _, _ := signing.GenerateKey()
	if r := e.do("POST", "/v1/admin/trust", adminKey, trustDoc(t, 1, 0, []trustupdate.Key{keyOf(yPub)}, nil, []byte(signing.EncodePrivate(xPriv)))); r.status != 201 {
		t.Fatalf("u1: %d %s", r.status, r.body)
	}
	if !e.srv.keys.Has(signing.KeyID(yPub)) {
		t.Fatal("added key not trusted")
	}
	restartWith(e, pubOf(aPriv)) // X no longer configured: it cannot vouch for Y any more
	if e.srv.keys.Has(signing.KeyID(yPub)) || e.srv.keys.Has(signing.KeyID(pubOf(xPriv))) || !e.srv.keys.Has(signing.KeyID(pubOf(aPriv))) {
		t.Errorf("trusted: %v", e.srv.keys.IDs())
	}
	if !strings.Contains(e.srv.trustChainError(), "does not apply") {
		t.Errorf("chainError = %q", e.srv.trustChainError())
	}
}

// The record of configured keys: written at first start; when it is lost while the chain has rows, only the
// configured keys are trusted and it is reported, until an admin starts a new record.
func TestLostConfiguredRecordFailsClosed(t *testing.T) {
	aPriv, trustA := publisher(t)
	e := newEnv(t, trustA)
	if _, found, _ := e.st.LookupMeta(metaConfigured); !found {
		t.Fatal("no record written at first start")
	}
	nPub, _, _ := signing.GenerateKey()
	if r := e.do("POST", "/v1/admin/trust", adminKey, trustDoc(t, 1, 0, []trustupdate.Key{keyOf(nPub)}, nil, []byte(signing.EncodePrivate(aPriv)))); r.status != 201 {
		t.Fatalf("u1: %d %s", r.status, r.body)
	}
	if err := e.st.DeleteMeta(metaConfigured); err != nil {
		t.Fatal(err)
	}
	e.srv.refreshTrust()
	if e.srv.keys.Has(signing.KeyID(nPub)) || !e.srv.keys.Has(signing.KeyID(pubOf(aPriv))) {
		t.Errorf("trusted with the record lost: %v", e.srv.keys.IDs())
	}
	if r := e.do("GET", "/v1/admin/trust", adminKey, nil); !strings.Contains(string(r.body), "record of configured publisher keys is missing") {
		t.Errorf("not reported: %s", r.body)
	}
	if r := e.do("POST", "/v1/admin/trust/repair", adminKey, []byte(`{"resetConfiguredRecord":true}`)); r.status != 200 {
		t.Fatalf("repair: %d %s", r.status, r.body)
	}
	if !e.srv.keys.Has(signing.KeyID(nPub)) || e.srv.trustChainError() != "" {
		t.Errorf("after the repair: %v %q", e.srv.keys.IDs(), e.srv.trustChainError())
	}
}

// After the replay stops, a later update's removals apply only when validly signed against the state at the stop;
// repair deletes the damaged rows.
func TestRemovalsAfterStopAndRepair(t *testing.T) {
	oldPriv, trustOld := publisher(t)
	keepPriv, trustKeep := publisher(t)
	e := newEnv(t, func(c *config.Config) { trustOld(c); trustKeep(c) })
	oldID, keepID := signing.KeyID(pubOf(oldPriv)), signing.KeyID(pubOf(keepPriv))
	_, strayPriv, _ := signing.GenerateKey()
	old := []byte(signing.EncodePrivate(oldPriv))
	if err := e.st.AddTrustUpdate(store.TrustUpdate{Serial: 1, Prev: 0, Doc: "{corrupt"}); err != nil {
		t.Fatal(err)
	}
	u2 := trustDoc(t, 2, 1, nil, []string{oldID}, old)                                       // valid against the state at the stop
	u3 := trustDoc(t, 3, 2, nil, []string{keepID}, []byte(signing.EncodePrivate(strayPriv))) // not verifiable
	for i, d := range [][]byte{u2, u3} {
		if err := e.st.AddTrustUpdate(store.TrustUpdate{Serial: int64(i + 2), Prev: int64(i + 1), Doc: string(d)}); err != nil {
			t.Fatal(err)
		}
	}
	e.srv.refreshTrust()
	if e.srv.keys.Has(oldID) || !e.srv.keys.Has(keepID) {
		t.Errorf("trusted: %v", e.srv.keys.IDs())
	}
	if why := e.srv.trustChainError(); !strings.Contains(why, "does not parse") || !strings.Contains(why, "[3]") {
		t.Errorf("chainError = %q", why)
	}
	nPub, _, _ := signing.GenerateKey()
	if r := e.do("POST", "/v1/admin/trust", adminKey, trustDoc(t, 4, 3, []trustupdate.Key{keyOf(nPub)}, nil, old)); r.status == 201 {
		t.Error("update accepted on a broken chain")
	}
	r := e.do("POST", "/v1/admin/trust/repair", adminKey, []byte(`{"fromSerial":1}`))
	var out struct{ Deleted int64 }
	_ = json.Unmarshal(r.body, &out)
	if r.status != 200 || out.Deleted != 3 || e.srv.trustChainError() != "" || !e.srv.keys.Has(oldID) {
		t.Errorf("repair: %d %s", r.status, r.body)
	}
}

// An update stored ahead of its notBefore is not applied by the hub before then; the next update can follow it.
func TestFutureUpdateAppliesWhenDue(t *testing.T) {
	aPriv, trustA := publisher(t)
	e := newEnv(t, trustA)
	nPub, _, _ := signing.GenerateKey()
	doc := trustupdate.New(1, 0, time.Now().Add(time.Hour), time.Now().Add(48*time.Hour), []trustupdate.Key{keyOf(nPub)}, nil, 0, "later")
	if _, err := trustupdate.Sign(doc, aPriv); err != nil {
		t.Fatal(err)
	}
	b, _ := signing.Canonical(doc)
	if r := e.do("POST", "/v1/admin/trust", adminKey, b); r.status != 201 {
		t.Fatalf("future update: %d %s", r.status, r.body)
	}
	if e.srv.keys.Has(signing.KeyID(nPub)) {
		t.Error("applied before its notBefore")
	}
	rows, _ := e.st.TrustUpdates()
	rp := replayChain(e.srv.cfgKeys, []trustRow{{serial: rows[0].Serial, doc: rows[0].Doc}}, time.Now().Add(2*time.Hour))
	if rp.eff[signing.KeyID(nPub)] == nil {
		t.Error("not applied once due")
	}
	doc2 := trustupdate.New(2, 1, time.Now().Add(2*time.Hour), time.Now().Add(48*time.Hour), []trustupdate.Key{keyOf(nPub)}, nil, 0, "rename")
	if _, err := trustupdate.Sign(doc2, aPriv); err != nil {
		t.Fatal(err)
	}
	b2, _ := signing.Canonical(doc2)
	if r := e.do("POST", "/v1/admin/trust", adminKey, b2); r.status != 201 {
		t.Errorf("update after a pending one: %d %s", r.status, r.body)
	}
}

// The package signer comes from the verified manifest, not from the store's index.
func TestPackageSignerFromManifest(t *testing.T) {
	oldPriv, trustOld := publisher(t)
	keepPriv, trustKeep := publisher(t)
	e := newEnv(t, func(c *config.Config) { trustOld(c); trustKeep(c) })
	model := []byte("model bytes")
	if r := e.do("POST", "/v1/admin/packages", adminKey, tarBytes(pkgFiles(t, oldPriv, "pkg-x", "1", model))); r.status != 201 {
		t.Fatalf("upload: %d %s", r.status, r.body)
	}
	node := e.key("pi", "node", nil, 0)
	idx := filepath.Join(e.cfg.DataDir, "packages", "pkg-x", "1", ".index.json")
	b, err := os.ReadFile(idx)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	m["keyId"] = "" // an index without a signer: the manifest still says who signed it
	b, _ = json.Marshal(m)
	os.WriteFile(idx, b, 0o640)
	if r := e.do("GET", "/v1/packages/pkg-x/1/model.tflite", node, nil); r.status != 200 {
		t.Errorf("empty index keyId, trusted signer: %d", r.status)
	}
	restartWith(e, pubOf(keepPriv)) // the signer is removed; the index is told the kept key signed it
	m["keyId"] = signing.KeyID(pubOf(keepPriv))
	b, _ = json.Marshal(m)
	os.WriteFile(idx, b, 0o640)
	if r := e.do("GET", "/v1/packages/pkg-x/1/model.tflite", node, nil); r.status != 403 {
		t.Errorf("index names a trusted key, manifest an untrusted one: %d", r.status)
	}
	if r := e.do("GET", "/v1/packages/nope/1/model.tflite", node, nil); r.status != 404 {
		t.Errorf("missing package: %d", r.status)
	}
}

// Repair only repairs damage: a clean chain cannot lose rows, rows before the stop cannot be deleted, a readable
// record is not reset. A repair that is allowed is in the audit log.
func TestTrustRepairRefusals(t *testing.T) {
	aPriv, trustA := publisher(t)
	e := newEnv(t, trustA)
	a := []byte(signing.EncodePrivate(aPriv))
	nPub, _, _ := signing.GenerateKey()
	if r := e.do("POST", "/v1/admin/trust", adminKey, trustDoc(t, 1, 0, []trustupdate.Key{keyOf(nPub)}, nil, a)); r.status != 201 {
		t.Fatalf("u1: %d %s", r.status, r.body)
	}
	repair := func(body string) int { return e.do("POST", "/v1/admin/trust/repair", adminKey, []byte(body)).status }
	if st := repair(`{"fromSerial":1}`); st != 409 {
		t.Errorf("deleting rows of a clean chain: %d", st)
	}
	if st := repair(`{"resetConfiguredRecord":true}`); st != 409 {
		t.Errorf("resetting a readable record: %d", st)
	}
	if err := e.st.AddTrustUpdate(store.TrustUpdate{Serial: 2, Prev: 1, Doc: "{corrupt"}); err != nil {
		t.Fatal(err)
	}
	e.srv.refreshTrust()
	if st := repair(`{"fromSerial":1}`); st != 409 {
		t.Errorf("deleting a validly applied row before the stop: %d", st)
	}
	if !e.srv.keys.Has(signing.KeyID(nPub)) {
		t.Error("the valid update 1 was lost")
	}
	if st := repair(`{"fromSerial":2}`); st != 200 || e.srv.trustChainError() != "" {
		t.Errorf("repair from the stop: %d %q", st, e.srv.trustChainError())
	}
	for i := 0; i < 100; i++ {
		e.st.Flush()
		if rows, _, _ := e.st.AuditPage(50, 0, "", ""); func() bool {
			for _, r := range rows {
				if r.Method == "TRUST-REPAIR" {
					return true
				}
			}
			return false
		}() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Error("no audit entry for the repair")
}
