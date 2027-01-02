// SPDX-License-Identifier: Apache-2.0

package sealing

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Device key algorithms (docs/E2E.md §2).
const (
	AlgEd25519 = "ed25519" // raw 32-byte public key, 64-byte signature (Linux nodes)
	AlgES256   = "es256"   // DER SubjectPublicKeyInfo of a P-256 key, DER ECDSA-SHA256 signature (Android Keystore)
)

// Job key lifetime limits.
const (
	MaxJobKeyLifetime = 31 * 24 * time.Hour
	JobKeyEarly       = 24 * time.Hour // a bundle is accepted from iat − this (clock skew)
)

// Device is the signing key in a job key bundle. Attestation (optional) is the Android Key Attestation chain of
// the device key, base64 DER, leaf first; carried through unverified for now.
type Device struct {
	Alg         string   `json:"alg"`
	Pub         string   `json:"pub"`
	Attestation []string `json:"attestation,omitempty"`
}

// JobKey is a node's signed job key bundle (hello "jobKey").
type JobKey struct {
	V      int    `json:"v"`
	KID    string `json:"kid"`
	Pub    string `json:"pub"`
	IAT    int64  `json:"iat"`
	Exp    int64  `json:"exp"`
	Device Device `json:"device"`
	Sig    string `json:"sig"`
}

// Bundle versions: V1 is a node's own job key, signed by its long-term device key; V2 is a per-buyer job key, signed
// by the device key the node derived for one buyer pseudonym (docs/E2E.md §3, "Per-buyer keys"). Both have the same
// fields; the signed message names the version, so a signature of one never verifies as the other.
const (
	V1 = 1
	V2 = 2
)

// Message is the byte string the device key signs for a v1 bundle.
func Message(kid, pub string, iat, exp int64) []byte { return MessageV(V1, kid, pub, iat, exp) }

// MessageV is the byte string the device key signs for a bundle of version v.
func MessageV(v int, kid, pub string, iat, exp int64) []byte {
	return []byte("aigw-jobkey-v" + strconv.Itoa(v) + "\n" + kid + "\n" + pub + "\n" + strconv.FormatInt(iat, 10) + "\n" + strconv.FormatInt(exp, 10))
}

// PublicKey is the decoded X25519 job key.
func (k *JobKey) PublicKey() ([]byte, error) {
	b, err := base64.StdEncoding.Strict().DecodeString(k.Pub)
	if err != nil || len(b) != 32 {
		return nil, invalid("job key: pub must be 32 bytes, standard base64")
	}
	return b, nil
}

func (k *JobKey) devicePub() ([]byte, error) {
	b, err := base64.StdEncoding.Strict().DecodeString(k.Device.Pub)
	if err != nil || len(b) == 0 || len(b) > 512 {
		return nil, invalid("job key: device.pub must be base64")
	}
	return b, nil
}

// Fingerprint is the device key's full fingerprint (64 hex), "" when the bundle is malformed.
func (k *JobKey) Fingerprint() string {
	b, err := k.devicePub()
	if err != nil {
		return ""
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// Short is the 20-hex form people compare, in groups of four ("7c1e 0a59 d3b2 6f84 91ac").
func Short(fingerprint string) string {
	if len(fingerprint) < 20 {
		return ""
	}
	s := fingerprint[:20]
	return s[0:4] + " " + s[4:8] + " " + s[8:12] + " " + s[12:16] + " " + s[16:20]
}

// Validate checks the bundle: version, kid, lifetime at now, and the device signature. That proves only that the
// node holds *some* device key (the bundle is self-signed): it is the hub's check of a hello. Clients must use
// Trust, which also requires a pin.
func (k *JobKey) Validate(now time.Time) error {
	if k == nil {
		return invalid("no job key")
	}
	if k.V != V1 && k.V != V2 {
		return invalid(fmt.Sprintf("job key: unsupported version %d", k.V))
	}
	pub, err := k.PublicKey()
	if err != nil {
		return err
	}
	if k.KID != KeyID(pub) {
		return invalid("job key: kid does not match pub")
	}
	iat, exp := time.Unix(k.IAT, 0), time.Unix(k.Exp, 0)
	if !exp.After(iat) || exp.Sub(iat) > MaxJobKeyLifetime {
		return invalid("job key: lifetime must be 1 s … 31 days")
	}
	if now.Before(iat.Add(-JobKeyEarly)) || !now.Before(exp) {
		return fmt.Errorf("%w: job key %s expired or not yet valid", ErrUnknownKey, k.KID)
	}
	return k.verifyDevice(MessageV(k.V, k.KID, k.Pub, k.IAT, k.Exp), k.Sig)
}

// ProofMessage is what a node signs with its device key to prove it holds it (proof of possession, v2): the hub's
// name from the welcome (so a proof made for one hub is useless at another), the hub's nonce and the kid of the
// bundle it advertised (docs/E2E.md §2). v1 proofs (no hub name) are not accepted.
func ProofMessage(hub, nonce, kid string) []byte {
	return []byte("aigw-device-pop-v2\n" + hub + "\n" + nonce + "\n" + kid)
}

// VerifyProof checks a node's proof of possession of k's device key for this hub and nonce (sig: base64).
func (k *JobKey) VerifyProof(hub, nonce, sig string) error {
	if nonce == "" || hub == "" || strings.ContainsRune(hub, '\n') {
		return invalid("no hub name or nonce")
	}
	return k.verifyDevice(ProofMessage(hub, nonce, k.KID), sig)
}

// BuyerProofMessage is what a node signs with the device key it derived for one buyer pseudonym to prove it holds
// it: the hub's name, the nonce of the hub's jobKeyFor, the pseudonym and the kid of the v2 bundle it answers with
// (docs/E2E.md §3, "Per-buyer keys"). It never verifies as a v2 proof of the node's own device key.
func BuyerProofMessage(hub, nonce, buyer, kid string) []byte {
	return []byte("aigw-buyer-pop-v1\n" + hub + "\n" + nonce + "\n" + buyer + "\n" + kid)
}

// VerifyBuyerProof checks a node's proof of possession of k's (per-buyer) device key for this hub, nonce and buyer
// pseudonym (sig: base64).
func (k *JobKey) VerifyBuyerProof(hub, nonce, buyer, sig string) error {
	if nonce == "" || hub == "" || strings.ContainsRune(hub, '\n') || !ValidBuyer(buyer) {
		return invalid("no hub name, nonce or buyer")
	}
	return k.verifyDevice(BuyerProofMessage(hub, nonce, buyer, k.KID), sig)
}

// SameDevice reports whether k and o are signed by the same device key.
func (k *JobKey) SameDevice(o *JobKey) bool {
	return k != nil && o != nil && k.Device.Alg == o.Device.Alg && k.Device.Pub == o.Device.Pub
}

func (k *JobKey) verifyDevice(msg []byte, sigB64 string) error {
	dpub, err := k.devicePub()
	if err != nil {
		return err
	}
	sig, err := base64.StdEncoding.DecodeString(sigB64)
	if err != nil {
		return invalid("job key: sig must be base64")
	}
	switch k.Device.Alg {
	case AlgEd25519:
		if len(dpub) != ed25519.PublicKeySize || !ed25519.Verify(dpub, msg, sig) {
			return invalid("job key: bad device signature")
		}
	case AlgES256:
		pk, err := x509.ParsePKIXPublicKey(dpub)
		ek, ok := pk.(*ecdsa.PublicKey)
		if err != nil || !ok || ek.Curve != elliptic.P256() {
			return invalid("job key: es256 needs a P-256 SubjectPublicKeyInfo")
		}
		h := sha256.Sum256(msg)
		if !ecdsa.VerifyASN1(ek, h[:], sig) {
			return invalid("job key: bad device signature")
		}
	default:
		return invalid("job key: unknown device alg " + strconv.Quote(k.Device.Alg))
	}
	return nil
}

// Pinning errors (client side only, never on the wire).
var (
	ErrUnpinned = errors.New("job_key_unpinned") // no pin for this node and the caller did not opt in to TOFU
	ErrMismatch = errors.New("job_key_mismatch") // the device key is not the pinned one
)

// Trust is the client's check before sealing to k: Validate, then the device fingerprint must match pin. With an
// empty pin it fails with ErrUnpinned unless allowUnpinned is set, an explicit trust-on-first-use choice; the
// caller must then store the returned fingerprint as the node's pin (docs/E2E.md §5). It returns the full
// fingerprint.
func (k *JobKey) Trust(now time.Time, pin string, allowUnpinned bool) (string, error) {
	if err := k.Validate(now); err != nil {
		return "", err
	}
	fp := k.Fingerprint()
	if strings.TrimSpace(pin) == "" {
		if !allowUnpinned {
			return "", fmt.Errorf("%w: no pinned device fingerprint for job key %s (pin the one that your own device shows; a stranger's can only be trusted on first use. A device pinned before may be offline, or back under a new name after it was installed again)", ErrUnpinned, k.KID)
		}
		return fp, nil
	}
	if !k.MatchesPin(pin) {
		return "", fmt.Errorf("%w: device key %s is not the pinned %s", ErrMismatch, Short(fp), pin)
	}
	return fp, nil
}

// MatchesPin reports whether the device fingerprint starts with pin (hex, spaces and colons ignored, at least the
// 20 digits of the short form).
func (k *JobKey) MatchesPin(pin string) bool {
	want := strings.ToLower(strings.NewReplacer(" ", "", ":", "").Replace(pin))
	got := k.Fingerprint()
	return len(want) >= 20 && len(want) <= len(got) && subtle.ConstantTimeCompare([]byte(got[:len(want)]), []byte(want)) == 1
}

// SignEd25519 builds a v1 bundle for job, signed by an Ed25519 device key.
func SignEd25519(job *ecdh.PublicKey, device ed25519.PrivateKey, iat, exp time.Time) *JobKey {
	return SignEd25519V(V1, job, device, iat, exp)
}

// SignEd25519V builds a bundle of version v (V1 or V2) for job, signed by an Ed25519 device key.
func SignEd25519V(v int, job *ecdh.PublicKey, device ed25519.PrivateKey, iat, exp time.Time) *JobKey {
	pub := base64.StdEncoding.EncodeToString(job.Bytes())
	kid := KeyID(job.Bytes())
	k := &JobKey{V: v, KID: kid, Pub: pub, IAT: iat.Unix(), Exp: exp.Unix(),
		Device: Device{Alg: AlgEd25519, Pub: base64.StdEncoding.EncodeToString(device.Public().(ed25519.PublicKey))}}
	k.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(device, MessageV(v, kid, pub, k.IAT, k.Exp)))
	return k
}
