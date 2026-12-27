// SPDX-License-Identifier: Apache-2.0

package sealing

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hpke"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type vectors struct {
	RFC9180 struct {
		Info, SkRm, PkRm, Enc string
		Encryptions           []struct{ Aad, Pt, Ct string }
	} `json:"rfc9180"`
	JobKey struct {
		JobSk, JobPub, KID, DeviceSeed, Fingerprint, Short string
		Bundle                                             JobKey
		Now                                                int64
	} `json:"jobKey"`
	JobKeyES256 struct {
		Bundle      JobKey
		Fingerprint string
		Now         int64
	} `json:"jobKeyES256"`
	Request struct {
		Node, Model, JTI, ContentType, Body, ResponseSk, ResponsePub, Envelope string
		IAT                                                                    int64
	} `json:"request"`
	Response struct{ ContentType, Body, Envelope string } `json:"response"`
	Direct   struct {
		Node, Model, JTI, ContentType, Body, Envelope string
		IAT                                           int64
	} `json:"directRequest"`
}

func load(t *testing.T) vectors {
	t.Helper()
	b, err := os.ReadFile("testdata/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v vectors
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func x25519(t *testing.T, sk string) *ecdh.PrivateKey {
	t.Helper()
	k, err := ecdh.X25519().NewPrivateKey(unhex(t, sk))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestRFC9180(t *testing.T) {
	v := load(t).RFC9180
	sk, err := hpke.NewDHKEMPrivateKey(x25519(t, v.SkRm))
	if err != nil {
		t.Fatal(err)
	}
	if hex.EncodeToString(sk.PublicKey().Bytes()) != v.PkRm {
		t.Fatal("pkRm")
	}
	r, err := hpke.NewRecipient(unhex(t, v.Enc), sk, kdf, aead, unhex(t, v.Info))
	if err != nil {
		t.Fatal(err)
	}
	for i, e := range v.Encryptions {
		pt, err := r.Open(unhex(t, e.Aad), unhex(t, e.Ct))
		if err != nil || !bytes.Equal(pt, unhex(t, e.Pt)) {
			t.Fatalf("encryption %d: %v", i, err)
		}
	}
}

func TestRequestResponseVectors(t *testing.T) {
	v := load(t)
	ring := SingleKey{x25519(t, v.JobKey.JobSk)}
	b := Binding{v.Request.Node, v.Request.Model, v.Request.JTI}
	env := unhex(t, v.Request.Envelope)
	h, err := ParseHeader(env)
	if err != nil || h.Kind != KindRequest || h.KeyID() != v.JobKey.KID {
		t.Fatalf("header %+v %v", h, err)
	}
	r, err := OpenRequest(ring, b, env)
	if err != nil {
		t.Fatal(err)
	}
	if r.ContentType != v.Request.ContentType || r.IssuedAt.Unix() != v.Request.IAT || !bytes.Equal(r.Body, unhex(t, v.Request.Body)) ||
		hex.EncodeToString(r.rk) != v.Request.ResponsePub {
		t.Fatalf("opened %+v", r)
	}
	// The vector's answer opens with the client's pending state.
	p := &Pending{rk: x25519(t, v.Request.ResponseSk), reqEnc: r.Enc}
	ct, body, err := p.OpenResponse(unhex(t, v.Response.Envelope))
	if err != nil || ct != v.Response.ContentType || !bytes.Equal(body, unhex(t, v.Response.Body)) {
		t.Fatalf("response %q %v", ct, err)
	}
	// Our own (randomised) answer opens too.
	renv, err := r.SealResponse("application/json", []byte(`{"ok":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if ct, body, err = p.OpenResponse(renv); err != nil || ct != "application/json" || string(body) != `{"ok":true}` {
		t.Fatalf("own response %q %q %v", ct, body, err)
	}
	// Direct: bound to the ticket's jti.
	d := v.Direct
	if _, err := OpenRequest(ring, Binding{d.Node, d.Model, d.JTI}, unhex(t, d.Envelope)); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenRequest(ring, Binding{d.Node, d.Model, ""}, unhex(t, d.Envelope)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("direct without jti: %v", err)
	}
}

func TestBindingAndTamper(t *testing.T) {
	v := load(t)
	ring := SingleKey{x25519(t, v.JobKey.JobSk)}
	b := Binding{v.Request.Node, v.Request.Model, ""}
	env := unhex(t, v.Request.Envelope)
	for _, bad := range []Binding{{"tv", b.Model, ""}, {b.Node, "efficientnet-lite4", ""}, {b.Node, b.Model, "x"}, {b.Node + "\x00", b.Model, ""}} {
		if _, err := OpenRequest(ring, bad, env); !errors.Is(err, ErrInvalid) {
			t.Errorf("binding %+v: %v", bad, err)
		}
	}
	for _, i := range []int{0, 4, 5, 13, 20, 60, len(env) - 1} {
		e := bytes.Clone(env)
		e[i] ^= 1
		if _, err := OpenRequest(ring, b, e); err == nil {
			t.Errorf("flipped byte %d opened", i)
		}
	}
	other, _ := ecdh.X25519().GenerateKey(nil)
	if _, err := OpenRequest(SingleKey{other}, b, env); !errors.Is(err, ErrUnknownKey) || Status(err) != 409 {
		t.Errorf("other key: %v", err)
	}
	if _, err := OpenRequest(ring, b, env[:50]); !errors.Is(err, ErrInvalid) {
		t.Errorf("short: %v", err)
	}
	// A response cannot be opened by another request's state.
	_, p, err := SealRequest(ring.Priv.PublicKey().Bytes(), b, "image/jpeg", []byte("x"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.OpenResponse(unhex(t, v.Response.Envelope)); !errors.Is(err, ErrInvalid) {
		t.Errorf("foreign response: %v", err)
	}
}

func TestRoundTripAndReplay(t *testing.T) {
	job, _ := ecdh.X25519().GenerateKey(nil)
	b := Binding{"tv", "efficientnet-lite4", ""}
	now := time.Unix(1798761600, 0)
	body := bytes.Repeat([]byte{7}, 1<<20)
	env, p, err := SealRequest(job.PublicKey().Bytes(), b, "image/png", body, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(env) != HeaderLen+42+len("image/png")+len(body)+TagLen {
		t.Fatalf("size %d", len(env))
	}
	r, err := OpenRequest(SingleKey{job}, b, env)
	if err != nil || !bytes.Equal(r.Body, body) {
		t.Fatal(err)
	}
	g := NewReplayGuard(2)
	check := wallClock(g, now)
	if err := check(r, now.Add(10*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := check(r, now.Add(20*time.Second)); !errors.Is(err, ErrReplay) || Code(err) != "sealed_replay" {
		t.Fatalf("replay: %v", err)
	}
	if err := check(r, now.Add(301*time.Second)); !errors.Is(err, ErrStale) || Status(err) != 400 {
		t.Fatalf("stale: %v", err)
	}
	if err := check(r, now.Add(-301*time.Second)); !errors.Is(err, ErrStale) {
		t.Fatalf("future: %v", err)
	}
	for range 2 { // fill the guard with live entries
		e, _, _ := SealRequest(job.PublicKey().Bytes(), b, "image/png", nil, now)
		r2, _ := OpenRequest(SingleKey{job}, b, e)
		_ = check(r2, now)
	}
	e, _, _ := SealRequest(job.PublicKey().Bytes(), b, "image/png", nil, now)
	r3, _ := OpenRequest(SingleKey{job}, b, e)
	if err := check(r3, now); !errors.Is(err, ErrBusy) {
		t.Fatalf("full: %v", err)
	}
	later := now.Add(2 * MaxSkew)
	e4, _, _ := SealRequest(job.PublicKey().Bytes(), b, "image/png", nil, later)
	r4, _ := OpenRequest(SingleKey{job}, b, e4)
	if err := check(r4, later); err != nil { // the old ones expired
		t.Fatalf("after expiry: %v", err)
	}
	resp, _ := r.SealResponse("application/json", []byte("{}"))
	if ct, out, err := p.OpenResponse(resp); err != nil || ct != "application/json" || string(out) != "{}" {
		t.Fatal(err)
	}
	if _, _, err := SealRequest(job.PublicKey().Bytes(), b, "", nil, now); !errors.Is(err, ErrInvalid) {
		t.Fatal("empty content type accepted")
	}
	if _, _, err := SealRequest(job.PublicKey().Bytes(), b, "a\nb", nil, now); !errors.Is(err, ErrInvalid) {
		t.Fatal("control character accepted")
	}
}

func TestJobKeys(t *testing.T) {
	v := load(t)
	jk := v.JobKey
	now := time.Unix(jk.Now, 0)
	if err := jk.Bundle.Validate(now); err != nil {
		t.Fatal(err)
	}
	if jk.Bundle.Fingerprint() != jk.Fingerprint || Short(jk.Fingerprint) != jk.Short || !jk.Bundle.MatchesPin(jk.Short) ||
		jk.Bundle.MatchesPin("0000 0000 0000 0000 0000") || jk.Bundle.MatchesPin(jk.Short[:10]) {
		t.Fatal("fingerprint / pin")
	}
	// The same bundle is reproduced from the fixed keys (Ed25519 is deterministic).
	dev := ed25519.NewKeyFromSeed(unhex(t, jk.DeviceSeed))
	got := SignEd25519(x25519(t, jk.JobSk).PublicKey(), dev, time.Unix(jk.Bundle.IAT, 0), time.Unix(jk.Bundle.Exp, 0))
	if g, w := mustJSON(t, got), mustJSON(t, jk.Bundle); g != w {
		t.Fatalf("bundle %+v\nwant %+v", got, jk.Bundle)
	}
	if err := jk.Bundle.Validate(time.Unix(jk.Bundle.Exp, 0)); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("expired: %v", err)
	}
	for _, mut := range []func(*JobKey){
		func(k *JobKey) { k.Exp++ }, func(k *JobKey) { k.IAT-- }, func(k *JobKey) { k.KID = "0000000000000000" },
		func(k *JobKey) { k.V = 2 }, func(k *JobKey) { k.Device.Alg = "rsa" }, func(k *JobKey) { k.Exp = k.IAT + 32*86400 },
	} {
		k := jk.Bundle
		mut(&k)
		if err := k.Validate(now); err == nil {
			t.Errorf("mutated bundle verified: %+v", k)
		}
	}
	// Clients: fail closed without a pin unless TOFU is chosen explicitly.
	if _, err := jk.Bundle.Trust(now, "", false); !errors.Is(err, ErrUnpinned) {
		t.Fatalf("unpinned: %v", err)
	}
	if fp, err := jk.Bundle.Trust(now, "", true); err != nil || fp != jk.Fingerprint {
		t.Fatalf("tofu: %q %v", fp, err)
	}
	if fp, err := jk.Bundle.Trust(now, jk.Short, false); err != nil || fp != jk.Fingerprint {
		t.Fatalf("pinned: %q %v", fp, err)
	}
	if _, err := jk.Bundle.Trust(now, "0000 0000 0000 0000 0000", true); !errors.Is(err, ErrMismatch) {
		t.Fatalf("mismatch (even with TOFU allowed): %v", err)
	}
	if _, err := jk.Bundle.Trust(time.Unix(jk.Bundle.Exp, 0), jk.Short, false); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("expired pinned: %v", err)
	}
	e := v.JobKeyES256
	if err := e.Bundle.Validate(time.Unix(e.Now, 0)); err != nil || e.Bundle.Fingerprint() != e.Fingerprint {
		t.Fatal(err)
	}
	bad := e.Bundle
	bad.Exp--
	if bad.Validate(time.Unix(e.Now, 0)) == nil {
		t.Fatal("mutated es256 bundle verified")
	}
}

// TestCopiesIdentical: node-linux and the client libraries carry copies of the vectors (and node-linux of this
// package); they must not drift. Every copy lives in this repo and CI checks out all of it, so a missing copy
// (renamed, moved, split) fails the test instead of switching the check off.
func TestCopiesIdentical(t *testing.T) {
	root := filepath.Join("..", "..")
	copiesIdentical(t, root)
}

// TestCopiesIdenticalMissingCopyFails: a root without the copies must fail the check, not pass it.
func TestCopiesIdenticalMissingCopyFails(t *testing.T) {
	rec := &failRecorder{TB: t}
	copiesIdentical(rec, t.TempDir())
	if rec.fails != 4+4+2 {
		t.Fatalf("missing copies gave %d failures, want 10 (4 vectors, 4 Go files, 2 Java files)", rec.fails)
	}
}

type failRecorder struct {
	testing.TB
	fails int
}

func (r *failRecorder) Errorf(string, ...any) { r.fails++ }
func (r *failRecorder) Error(...any)          { r.fails++ }

func copiesIdentical(t testing.TB, root string) {
	read := func(p string) []byte {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Errorf("copy check: %v", err)
		}
		return b
	}
	want := read("testdata/vectors.json")
	for _, p := range []string{"node-linux/internal/sealing/testdata/vectors.json", "client/src/test/resources/sealing_vectors.json",
		"app/src/test/resources/sealing_vectors.json", "sdk/python/testdata/sealing_vectors.json"} {
		if got := read(filepath.Join(root, p)); got != nil && !bytes.Equal(got, want) {
			t.Errorf("%s differs from server/sealing/testdata/vectors.json", p)
		}
	}
	for _, f := range []string{"sealing.go", "jobkey.go", "replay.go", "buyer.go"} {
		want := read(f)
		if got := read(filepath.Join(root, "node-linux/internal/sealing", f)); got != nil && !bytes.Equal(got, want) {
			t.Errorf("node-linux/internal/sealing/%s differs from server/sealing/%s", f, f)
		}
	}
	// The Java copies (client library, app) differ only in their package line.
	cl := read(filepath.Join(root, "client/src/main/java/dev/kinherd/client/Sealing.java"))
	ap := read(filepath.Join(root, "app/src/main/java/dev/kinherd/app/sealing/Sealing.java"))
	if cl != nil && ap != nil {
		cl = bytes.Replace(cl, []byte("package dev.kinherd.client;"), []byte("package dev.kinherd.app.sealing;"), 1)
		if !bytes.Equal(cl, ap) {
			t.Error("app/…/sealing/Sealing.java differs from client/…/client/Sealing.java beyond the package line")
		}
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestProofOfPossession(t *testing.T) {
	v := load(t)
	jk := v.JobKey
	dev := ed25519.NewKeyFromSeed(unhex(t, jk.DeviceSeed))
	sig := base64.StdEncoding.EncodeToString(ed25519.Sign(dev, ProofMessage("home-hub", "bm9uY2U=", jk.KID)))
	if err := jk.Bundle.VerifyProof("home-hub", "bm9uY2U=", sig); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ hub, nonce, kid string }{{"home-hub", "other", jk.KID}, {"home-hub", "bm9uY2U=", "0000000000000000"},
		{"other-hub", "bm9uY2U=", jk.KID}} {
		s := base64.StdEncoding.EncodeToString(ed25519.Sign(dev, ProofMessage(c.hub, c.nonce, c.kid)))
		if jk.Bundle.VerifyProof("home-hub", "bm9uY2U=", s) == nil {
			t.Errorf("proof for %+v accepted", c)
		}
	}
	v1 := base64.StdEncoding.EncodeToString(ed25519.Sign(dev, []byte("aigw-device-pop-v1\nbm9uY2U=\n"+jk.KID)))
	if jk.Bundle.VerifyProof("home-hub", "bm9uY2U=", v1) == nil {
		t.Error("v1 proof accepted")
	}
	if jk.Bundle.VerifyProof("home-hub", "", sig) == nil || jk.Bundle.VerifyProof("", "bm9uY2U=", sig) == nil {
		t.Error("empty nonce or hub accepted")
	}
	other := jk.Bundle
	if !jk.Bundle.SameDevice(&other) {
		t.Error("same device")
	}
	other.Device.Pub = base64.StdEncoding.EncodeToString(make([]byte, 32))
	if jk.Bundle.SameDevice(&other) {
		t.Error("different device")
	}
}

func TestReplayGuardExpiresInOrder(t *testing.T) {
	job, _ := ecdh.X25519().GenerateKey(nil)
	b := Binding{"n", "m", ""}
	g := NewReplayGuard(3)
	now := time.Unix(1798761600, 0)
	check := wallClock(g, now)
	open := func(iat time.Time) *Request {
		e, _, _ := SealRequest(job.PublicKey().Bytes(), b, "text/plain", nil, iat)
		r, err := OpenRequest(SingleKey{job}, b, e)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	for i := range 3 {
		if err := check(open(now.Add(time.Duration(i)*time.Minute)), now.Add(4*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	if err := check(open(now.Add(4*time.Minute)), now.Add(4*time.Minute)); !errors.Is(err, ErrBusy) {
		t.Fatalf("full: %v", err)
	}
	// 10 min after the first: exactly one slot frees.
	at := now.Add(2*MaxSkew + time.Second)
	if err := check(open(at), at); err != nil {
		t.Fatal(err)
	}
	if err := check(open(at), at); !errors.Is(err, ErrBusy) {
		t.Fatalf("only one slot should have freed: %v", err)
	}
	g2 := NewReplayGuard(0)
	g2.NotBefore = now
	if err := g2.Check(open(now.Add(-time.Second)), now); !errors.Is(err, ErrStale) {
		t.Fatalf("not before: %v", err)
	}
}
