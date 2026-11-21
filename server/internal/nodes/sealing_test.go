// SPDX-License-Identifier: Apache-2.0

package nodes

import (
	"crypto/ecdh"
	"crypto/ed25519"
	"encoding/base64"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/sealing"
)

func TestCheckJobKey(t *testing.T) {
	m := NewManager(Config{HubName: "h", MaxInFlight: 2, Offline: time.Minute})
	job, _ := ecdh.X25519().GenerateKey(nil)
	_, dev, _ := ed25519.GenerateKey(nil)
	now := time.Now()
	good := sealing.SignEd25519(job.PublicKey(), dev, now, now.Add(time.Hour))
	if k := m.checkJobKey("tv", good); k == nil || k.KID != good.KID {
		t.Fatal("valid bundle refused")
	}
	forged := *good
	forged.Exp++
	expired := sealing.SignEd25519(job.PublicKey(), dev, now.Add(-2*time.Hour), now.Add(-time.Hour))
	long := sealing.SignEd25519(job.PublicKey(), dev, now, now.Add(40*24*time.Hour))
	for name, k := range map[string]*sealing.JobKey{"forged": &forged, "expired": expired, "too long": long} {
		if m.checkJobKey("tv", k) != nil {
			t.Errorf("%s bundle accepted", name)
		}
	}
	att := *good
	att.Device.Attestation = make([]string, 20)
	if k := m.checkJobKey("tv", &att); k == nil || len(k.Device.Attestation) != 8 {
		t.Fatal("attestation chain not bounded")
	}
}

type testDevice struct {
	dev ed25519.PrivateKey
	now time.Time
}

func newDevice(now time.Time) testDevice {
	_, d, _ := ed25519.GenerateKey(nil)
	return testDevice{d, now}
}

func (d testDevice) bundle() *sealing.JobKey {
	job, _ := ecdh.X25519().GenerateKey(nil)
	return sealing.SignEd25519(job.PublicKey(), d.dev, d.now, d.now.Add(8*24*time.Hour))
}

func (d testDevice) proof(nonce, kid string) protocol.JobKeyProof {
	return d.proofFor("h", nonce, kid)
}

func (d testDevice) proofFor(hub, nonce, kid string) protocol.JobKeyProof {
	return protocol.JobKeyProof{Type: protocol.TypeJobKeyProof, KID: kid,
		Sig: base64.StdEncoding.EncodeToString(ed25519.Sign(d.dev, sealing.ProofMessage(hub, nonce, kid)))}
}

func TestJobKeyProofOfPossession(t *testing.T) {
	now := time.Now()
	m := NewManager(Config{HubName: "h", MaxInFlight: 2, Offline: time.Minute})
	m.now = func() time.Time { return now }
	connect := func(name string, k *sealing.JobKey) (*Node, string) {
		n := &Node{Name: name, Source: SourceWebSocket}
		nonce := n.offerJobKey(m.checkJobKey(name, k))
		m.mu.Lock()
		m.nodes[name] = n
		m.mu.Unlock()
		return n, nonce
	}
	tvDev := newDevice(now)
	b := tvDev.bundle()
	tv, nonce := connect("tv", b)
	if nonce == "" || m.JobKey("tv") != nil || m.HoldsJobKey("tv", b.KID) {
		t.Fatal("job key routable before its proof")
	}
	for _, bad := range []protocol.JobKeyProof{tvDev.proof("another nonce", b.KID), newDevice(now).proof(nonce, b.KID),
		tvDev.proofFor("other-hub", nonce, b.KID)} { // wrong nonce, another device, made for another hub
		if st := m.proveJobKey(tv, bad); st.Status != protocol.JobKeyRefused || st.Reason == "" {
			t.Fatalf("bad proof: %+v", st)
		}
	}
	if m.JobKey("tv") != nil {
		t.Fatal("bad proof accepted")
	}
	if st := m.proveJobKey(tv, tvDev.proof(nonce, b.KID)); st.Status != protocol.JobKeyActive {
		t.Fatalf("valid proof: %+v", st)
	}
	if m.JobKey("tv") == nil || !m.HoldsJobKey("tv", b.KID) {
		t.Fatal("valid proof refused")
	}
	if st := m.proveJobKey(tv, tvDev.proof(nonce, b.KID)); st.Status != protocol.JobKeyActive { // a retry
		t.Fatalf("repeated proof: %+v", st)
	}

	// A node replaying tv's bundle cannot prove it; and even with a proof (a leaked device key) the first holder
	// keeps it.
	evil, evilNonce := connect("evil", b)
	m.proveJobKey(evil, protocol.JobKeyProof{KID: b.KID, Sig: base64.StdEncoding.EncodeToString(make([]byte, 64))})
	m.proveJobKey(evil, tvDev.proof(evilNonce, b.KID))
	if m.JobKey("evil") != nil || m.HoldsJobKey("evil", b.KID) {
		t.Fatal("a second node took over tv's job key")
	}
	// Same device key, new job key on another node: refused too.
	b2 := tvDev.bundle()
	evil2, n2 := connect("evil2", b2)
	m.proveJobKey(evil2, tvDev.proof(n2, b2.KID))
	if m.JobKey("evil2") != nil {
		t.Fatal("a second node took over tv's device key")
	}

	// Rotation in a heartbeat: same proven device, previous kid still routable until it expires.
	m.rotateJobKey(tv, newDevice(now).bundle()) // another device: ignored
	if m.JobKey("tv").KID != b.KID {
		t.Fatal("foreign bundle rotated in")
	}
	r := tvDev.bundle()
	m.rotateJobKey(tv, r)
	if m.JobKey("tv").KID != r.KID || !m.HoldsJobKey("tv", b.KID) || !m.HoldsJobKey("tv", r.KID) {
		t.Fatal("rotation")
	}
	m.rotateJobKey(tv, r) // repeated: no-op
	if !m.HoldsJobKey("tv", b.KID) {
		t.Fatal("repeating the bundle dropped the previous key")
	}
	now = now.Add(9 * 24 * time.Hour)
	if m.HoldsJobKey("tv", b.KID) || m.JobKey("tv") != nil {
		t.Fatal("expired job keys still routed")
	}
}
