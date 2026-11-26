// SPDX-License-Identifier: Apache-2.0

package hub

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"

	"kinherd.dev/hub/node-linux/internal/sealing"
)

func TestLinkSealedRuns(t *testing.T) {
	h := newHub(t)
	keys := newTestKeys()
	l := &Link{URL: h.url(), Token: "t", Name: "box", AppVersion: "test", Backend: &fakeBackend{}, MaxInFlight: 2, JobKeys: keys}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go l.Run(ctx)
	c := <-h.conns
	hello := readJSON(t, c)
	raw, _ := json.Marshal(hello["jobKey"])
	var jk sealing.JobKey
	if json.Unmarshal(raw, &jk) != nil || jk.Validate(time.Now()) != nil || jk.Fingerprint() != keys.Fingerprint() {
		t.Fatalf("hello jobKey %s", raw)
	}
	write(t, c, map[string]any{"type": "welcome", "hub": "test-hub", "heartbeatSec": 30, "node": "box-1", "sealingNonce": "bm9uY2U="})
	proof := readJSON(t, c)
	if proof["type"] != "jobKeyProof" || proof["kid"] != jk.KID || jk.VerifyProof("test-hub", "bm9uY2U=", proof["sig"].(string)) != nil {
		t.Fatalf("proof %v", proof)
	}
	if l.Status().Sealing != "pending proof" {
		t.Fatalf("status %q", l.Status().Sealing)
	}
	write(t, c, map[string]any{"type": "jobKeyStatus", "kid": jk.KID, "status": "active"})
	for deadline := time.Now().Add(2 * time.Second); l.Status().Sealing != "active" && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if l.Status().Sealing != "active" {
		t.Fatalf("status %q", l.Status().Sealing)
	}
	for deadline := time.Now().Add(2 * time.Second); l.Status().NodeName != "box-1" && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	pub, _ := jk.PublicKey()
	run := func(id string, env []byte, model string) map[string]any {
		write(t, c, map[string]any{"type": "run", "id": id, "model": model, "contentType": sealing.ContentType, "bodyB64": base64.StdEncoding.EncodeToString(env)})
		return readJSON(t, c)
	}
	env, p, _ := sealing.SealRequest(pub, sealing.Binding{Node: "box-1", Model: "m1"}, "image/jpeg", []byte("secret"), time.Now())
	res := run("s1", env, "m1")
	body, _ := res["body"].(map[string]any)
	if res["status"].(float64) != 200 || body["output"] != nil || body["sealed"] == nil {
		t.Fatalf("sealed result %v", res)
	}
	renv, _ := base64.StdEncoding.DecodeString(body["sealed"].(string))
	ct, inner, err := p.OpenResponse(renv)
	if err != nil || ct != "application/json" {
		t.Fatal(err)
	}
	var out map[string]any
	if json.Unmarshal(inner, &out) != nil || out["output"].(map[string]any)["echo"] != "secret" {
		t.Fatalf("inner %s", inner)
	}
	if res := run("s2", env, "m1"); res["status"].(float64) != 409 || res["body"].(map[string]any)["error"].(map[string]any)["code"] != "sealed_replay" {
		t.Fatalf("replay %v", res)
	}
	// bound to the node name from the welcome, and to the model
	envName, _, _ := sealing.SealRequest(pub, sealing.Binding{Node: "box", Model: "m1"}, "image/jpeg", []byte("x"), time.Now())
	if res := run("s3", envName, "m1"); res["status"].(float64) != 400 {
		t.Fatalf("label instead of hub name %v", res)
	}
	envModel, p4, _ := sealing.SealRequest(pub, sealing.Binding{Node: "box-1", Model: "nope"}, "image/jpeg", []byte("x"), time.Now())
	res = run("s4", envModel, "nope")
	b4 := res["body"].(map[string]any)
	if res["status"].(float64) != 404 || b4["error"].(map[string]any)["code"] != "model_not_found" || b4["error"].(map[string]any)["message"] != "sealed" {
		t.Fatalf("sealed error %v", res)
	}
	renv, _ = base64.StdEncoding.DecodeString(b4["sealed"].(string))
	if _, inner, err := p4.OpenResponse(renv); err != nil || string(inner) == "" {
		t.Fatalf("sealed error detail: %v", err)
	}
	stale, _, _ := sealing.SealRequest(pub, sealing.Binding{Node: "box-1", Model: "m1"}, "image/jpeg", []byte("x"), time.Now().Add(-time.Hour))
	if res := run("s5", stale, "m1"); res["status"].(float64) != 400 || res["body"].(map[string]any)["error"].(map[string]any)["code"] != "sealed_stale" {
		t.Fatalf("stale %v", res)
	}
}

func TestLinkSealedWithoutKeys(t *testing.T) {
	h := newHub(t)
	l := &Link{URL: h.url(), Token: "t", Name: "box", AppVersion: "test", Backend: &fakeBackend{}, MaxInFlight: 2}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go l.Run(ctx)
	c := <-h.conns
	if hello := readJSON(t, c); hello["jobKey"] != nil {
		t.Fatalf("jobKey without keys: %v", hello)
	}
	write(t, c, map[string]any{"type": "welcome", "hub": "test-hub", "heartbeatSec": 30, "node": "box"})
	write(t, c, map[string]any{"type": "run", "id": "x", "model": "m1", "contentType": sealing.ContentType, "bodyB64": "QUlHVw=="})
	if res := readJSON(t, c); res["status"].(float64) != 409 {
		t.Fatalf("result %v", res)
	}
}

// testKeys is a minimal JobKeys (internal/jobkey cannot be imported here: it imports config, which imports hub).
type testKeys struct {
	sealing.SingleKey
	b   *sealing.JobKey
	dev ed25519.PrivateKey
}

func newTestKeys() *testKeys {
	job, _ := ecdh.X25519().GenerateKey(nil)
	_, dev, _ := ed25519.GenerateKey(nil)
	return &testKeys{SingleKey: sealing.SingleKey{Priv: job}, dev: dev, b: sealing.SignEd25519(job.PublicKey(), dev, time.Now(), time.Now().Add(time.Hour))}
}
func (k *testKeys) Bundle() *sealing.JobKey { return k.b }
func (k *testKeys) Rotate() (bool, error)   { return false, nil }
func (k *testKeys) Proof(hub, nonce, kid string) string {
	return base64.StdEncoding.EncodeToString(ed25519.Sign(k.dev, sealing.ProofMessage(hub, nonce, kid)))
}
func (k *testKeys) Fingerprint() string { return k.b.Fingerprint() }

// A refused or unanswered proof is logged, shown, and sent once more with the next heartbeat.
func TestLinkProofRetriedOnce(t *testing.T) {
	h := newHub(t)
	keys := newTestKeys()
	l := &Link{URL: h.url(), Token: "t", Name: "box", AppVersion: "test", Backend: &fakeBackend{}, MaxInFlight: 2, JobKeys: keys}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go l.Run(ctx)
	c := <-h.conns
	readJSON(t, c) // hello
	write(t, c, map[string]any{"type": "welcome", "hub": "test-hub", "heartbeatSec": 5, "node": "box", "sealingNonce": "bm9uY2U="})
	first := readJSON(t, c)
	write(t, c, map[string]any{"type": "jobKeyStatus", "kid": first["kid"], "status": "refused", "reason": "nope"})
	ctx2, c2 := context.WithTimeout(context.Background(), 8*time.Second)
	defer c2()
	proofs := 0
	for proofs < 1 {
		_, b, err := c.Read(ctx2)
		if err != nil {
			t.Fatal("no retried proof after the heartbeat")
		}
		var m map[string]any
		json.Unmarshal(b, &m)
		if m["type"] == "jobKeyProof" {
			proofs++
			if m["sig"] != first["sig"] {
				t.Fatal("retry differs")
			}
		}
	}
	if got := l.Status().Sealing; got != "refused: nope" {
		t.Fatalf("status %q", got)
	}
}

// Seller alias (docs/E2E.md §3): the hello lists seal-alias, a sealed run opens with exactly the name its bind
// names (never the other, so a buyer cannot confirm a guessed real name), and the inner answer has no servedBy.
func TestLinkSealedAliasBinding(t *testing.T) {
	h := newHub(t)
	keys := newTestKeys()
	l := &Link{URL: h.url(), Token: "t", Name: "box", AppVersion: "test", Backend: &fakeBackend{}, MaxInFlight: 2, JobKeys: keys}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go l.Run(ctx)
	c := <-h.conns
	hello := readJSON(t, c)
	if fs, _ := hello["features"].([]any); len(fs) < 2 || fs[len(fs)-2] != FeatureSealAlias || fs[len(fs)-1] != FeatureRevocations {
		t.Fatalf("hello features %v", hello["features"])
	}
	raw, _ := json.Marshal(hello["jobKey"])
	var jk sealing.JobKey
	_ = json.Unmarshal(raw, &jk)
	write(t, c, map[string]any{"type": "welcome", "hub": "test-hub", "heartbeatSec": 30, "node": "alice.box", "sealAlias": "dev-abcdefghijklmnop"})
	for deadline := time.Now().Add(2 * time.Second); l.Status().NodeName != "alice.box" && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	pub, _ := jk.PublicKey()
	run := func(id, node, bind string) (map[string]any, *sealing.Pending) {
		env, p, _ := sealing.SealRequest(pub, sealing.Binding{Node: node, Model: "m1"}, "image/jpeg", []byte(id), time.Now())
		f := map[string]any{"type": "run", "id": id, "model": "m1", "contentType": sealing.ContentType, "bodyB64": base64.StdEncoding.EncodeToString(env)}
		if bind != "" {
			f["bind"] = bind
		}
		write(t, c, f)
		return readJSON(t, c), p
	}
	res, p := run("a1", "dev-abcdefghijklmnop", BindAlias)
	if res["status"].(float64) != 200 {
		t.Fatalf("alias-bound run %v", res)
	}
	renv, _ := base64.StdEncoding.DecodeString(res["body"].(map[string]any)["sealed"].(string))
	_, inner, err := p.OpenResponse(renv)
	var out map[string]any
	if err != nil || json.Unmarshal(inner, &out) != nil || out["servedBy"] != nil {
		t.Fatalf("inner %s %v", inner, err)
	}
	if res, _ := run("a2", "alice.box", BindAlias); res["status"].(float64) != 400 {
		t.Fatalf("real name under an alias binding opened: %v", res)
	}
	if res, _ := run("a3", "dev-abcdefghijklmnop", ""); res["status"].(float64) != 400 {
		t.Fatalf("alias without bind opened: %v", res)
	}
	if res, _ := run("a4", "alice.box", BindName); res["status"].(float64) != 200 {
		t.Fatalf("name-bound run %v", res)
	}
}

// testBuyerKeys adds per-buyer keys to testKeys.
type testBuyerKeys struct {
	*testKeys
	*sealing.BuyerKeys
}

func (k testBuyerKeys) BuyerBundle(buyer string) (*sealing.JobKey, error) {
	return k.BuyerKeys.Bundle(buyer)
}
func (k testBuyerKeys) BuyerProof(hub, nonce, buyer, kid string) (string, error) {
	return k.BuyerKeys.Proof(hub, nonce, buyer, kid)
}
func (k testBuyerKeys) BuyerRing(buyer string) sealing.KeyRing { return k.BuyerKeys.Ring(buyer) }
func (k testBuyerKeys) Bundle() *sealing.JobKey                { return k.testKeys.Bundle() }
func (k testBuyerKeys) Proof(hub, nonce, kid string) string    { return k.testKeys.Proof(hub, nonce, kid) }

// Per-buyer keys (docs/E2E.md §3): the hello lists per-buyer-keys, a jobKeyFor gets that buyer's v2 bundle and
// proof, and a run carrying the buyer opens only with that buyer's keys and the run's alias.
func TestLinkPerBuyerKeys(t *testing.T) {
	h := newHub(t)
	base := newTestKeys()
	bk, err := sealing.NewBuyerKeys(base.dev.Seed(), time.Now(), nil, 4)
	if err != nil {
		t.Fatal(err)
	}
	keys := testBuyerKeys{base, bk}
	l := &Link{URL: h.url(), Token: "t", Name: "box", AppVersion: "test", Backend: &fakeBackend{}, MaxInFlight: 2, JobKeys: keys}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go l.Run(ctx)
	c := <-h.conns
	hello := readJSON(t, c)
	if fs, _ := hello["features"].([]any); len(fs) < 3 || fs[len(fs)-3] != FeatureSealAlias || fs[len(fs)-2] != FeaturePerBuyerKeys || fs[len(fs)-1] != FeatureRevocations {
		t.Fatalf("hello features %v", hello["features"])
	}
	write(t, c, map[string]any{"type": "welcome", "hub": "test-hub", "heartbeatSec": 30, "node": "alice.box", "sealAlias": "dev-abcdefghijklmnop"})
	for deadline := time.Now().Add(2 * time.Second); l.Status().NodeName != "alice.box" && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	const buyerA, buyerB = "aaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbb"
	ask := func(buyer string) (sealing.JobKey, map[string]any) {
		write(t, c, map[string]any{"type": "jobKeyFor", "buyer": buyer, "nonce": "bm9uY2U="})
		a := readJSON(t, c)
		raw, _ := json.Marshal(a["jobKey"])
		var jk sealing.JobKey
		_ = json.Unmarshal(raw, &jk)
		return jk, a
	}
	ja, a := ask(buyerA)
	if a["type"] != "buyerJobKey" || a["buyer"] != buyerA || a["nonce"] != "bm9uY2U=" || ja.V != sealing.V2 || ja.Validate(time.Now()) != nil {
		t.Fatalf("answer %v", a)
	}
	if err := ja.VerifyBuyerProof("test-hub", "bm9uY2U=", buyerA, a["sig"].(string)); err != nil {
		t.Fatal(err)
	}
	if ja.SameDevice(base.b) {
		t.Fatal("per-buyer bundle signed by the node's own device key")
	}
	jb, _ := ask(buyerB)
	if jb.KID == ja.KID || jb.SameDevice(&ja) {
		t.Fatal("two buyers share a key")
	}
	if _, bad := ask("Not A Pseudonym"); bad["error"] == nil || bad["jobKey"] != nil {
		t.Fatalf("malformed pseudonym answered %v", bad)
	}
	run := func(id string, jk sealing.JobKey, node, buyer, alias string) map[string]any {
		pub, _ := jk.PublicKey()
		env, _, _ := sealing.SealRequest(pub, sealing.Binding{Node: node, Model: "m1"}, "image/jpeg", []byte(id), time.Now())
		write(t, c, map[string]any{"type": "run", "id": id, "model": "m1", "contentType": sealing.ContentType, "bodyB64": base64.StdEncoding.EncodeToString(env),
			"bind": BindAlias, "buyer": buyer, "alias": alias})
		return readJSON(t, c)
	}
	if res := run("p1", ja, "dev-buyeraaaaaaaaaaaa", buyerA, "dev-buyeraaaaaaaaaaaa"); res["status"].(float64) != 200 {
		t.Fatalf("per-buyer run %v", res)
	}
	if res := run("p2", ja, "dev-buyeraaaaaaaaaaaa", buyerB, "dev-buyeraaaaaaaaaaaa"); res["status"].(float64) != 409 {
		t.Fatalf("another buyer's key opened: %v", res)
	}
	if res := run("p3", ja, "dev-abcdefghijklmnop", buyerA, "dev-buyeraaaaaaaaaaaa"); res["status"].(float64) != 400 {
		t.Fatalf("the welcome alias opened a per-buyer run: %v", res)
	}
	if res := run("p4", ja, "", buyerA, ""); res["status"].(float64) != 409 {
		t.Fatalf("per-buyer run without alias: %v", res)
	}
	// the node's own key does not open a per-buyer run
	if res := run("p5", *base.b, "dev-buyeraaaaaaaaaaaa", buyerA, "dev-buyeraaaaaaaaaaaa"); res["status"].(float64) != 409 {
		t.Fatalf("own key under a buyer: %v", res)
	}
}
