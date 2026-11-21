// SPDX-License-Identifier: Apache-2.0

// Package sealing implements end-to-end sealing of jobs from a client to a node app (docs/E2E.md): HPKE (RFC 9180)
// base mode with DHKEM(X25519, HKDF-SHA256), HKDF-SHA256 and ChaCha20-Poly1305 over Go's crypto/hpke, the binary
// envelope, signed job key bundles and the node's replay guard.
//
// The hub only calls ParseHeader (it never opens envelopes); nodes call OpenRequest and SealResponse; clients
// call SealRequest and Pending.OpenResponse. node-linux carries an identical copy (internal/sealing).
package sealing

import (
	"crypto/ecdh"
	"crypto/hpke"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ContentType is the media type of a sealed body.
const ContentType = "application/aigw-sealed"

// Envelope layout (docs/E2E.md §3).
const (
	Version      = 1
	KindRequest  = 1
	KindResponse = 2
	HeaderLen    = 46 // magic 4, version 1, kind 1, kid 8, enc 32
	TagLen       = 16
	MinRequest   = HeaderLen + 42 + TagLen // empty content type is refused, so real requests are longer
	MaxEnvelope  = 64 << 20
	MaxSkew      = 300 * time.Second
)

var magic = [4]byte{'A', 'I', 'G', 'W'}

const (
	infoRequest  = "aigw-sealed-v1 request"
	infoResponse = "aigw-sealed-v1 response"
)

// Errors. Code maps them to the wire codes of docs/E2E.md §7.
var (
	ErrInvalid    = errors.New("sealed_invalid")
	ErrUnknownKey = errors.New("job_key_unknown")
	ErrStale      = errors.New("sealed_stale")
	ErrReplay     = errors.New("sealed_replay")
	ErrBusy       = errors.New("busy")
)

// Code is the wire error code of err ("sealed_invalid" for anything unknown).
func Code(err error) string {
	for _, e := range []error{ErrUnknownKey, ErrStale, ErrReplay, ErrBusy, ErrInvalid} {
		if errors.Is(err, e) {
			return e.Error()
		}
	}
	return ErrInvalid.Error()
}

// Status is the HTTP status of err (docs/E2E.md §7).
func Status(err error) int {
	switch {
	case errors.Is(err, ErrUnknownKey), errors.Is(err, ErrReplay):
		return 409
	case errors.Is(err, ErrBusy):
		return 429
	default:
		return 400
	}
}

func invalid(msg string) error { return fmt.Errorf("%w: %s", ErrInvalid, msg) }

var (
	kem  = hpke.DHKEM(ecdh.X25519())
	kdf  = hpke.HKDFSHA256()
	aead = hpke.ChaCha20Poly1305()
)

// KeyID is the 16-hex id of an X25519 public key: the first 8 bytes of its SHA-256.
func KeyID(pub []byte) string {
	h := sha256.Sum256(pub)
	return hex.EncodeToString(h[:8])
}

// Header is the clear part of an envelope.
type Header struct {
	Kind byte
	KID  [8]byte
	Enc  [32]byte
}

// KeyID is the kid in hex.
func (h Header) KeyID() string { return hex.EncodeToString(h.KID[:]) }

// ParseHeader checks an envelope's framing (magic, version, kind, size) without opening it.
func ParseHeader(env []byte) (Header, error) {
	var h Header
	if len(env) < HeaderLen+TagLen || [4]byte(env[:4]) != magic {
		return h, invalid("not an aigw-sealed envelope")
	}
	if len(env) > MaxEnvelope {
		return h, invalid("envelope too large")
	}
	if env[4] != Version {
		return h, invalid(fmt.Sprintf("unsupported envelope version %d", env[4]))
	}
	if env[5] != KindRequest && env[5] != KindResponse {
		return h, invalid("unknown envelope kind")
	}
	h.Kind = env[5]
	copy(h.KID[:], env[6:14])
	copy(h.Enc[:], env[14:46])
	return h, nil
}

// IsContentType reports whether a Content-Type header names a sealed body (parameters ignored).
func IsContentType(v string) bool {
	mt, _, _ := strings.Cut(v, ";")
	return strings.EqualFold(strings.TrimSpace(mt), ContentType)
}

// Binding is what a request's AAD binds it to: the node's name, the model id and, on a direct call, the ticket's
// jti (empty on the relay).
type Binding struct {
	Node, Model, JTI string
}

func (b Binding) aad(header14 []byte) ([]byte, error) {
	if strings.ContainsRune(b.Node+b.Model+b.JTI, 0) {
		return nil, invalid("binding fields must not contain NUL")
	}
	a := append([]byte(nil), header14...)
	a = append(a, "aigw-req-v1\x00"...)
	a = append(a, b.Node+"\x00"+b.Model+"\x00"+b.JTI...)
	return a, nil
}

func responseAAD(header14, reqEnc []byte) []byte {
	a := append([]byte(nil), header14...)
	a = append(a, "aigw-resp-v1\x00"...)
	return append(a, reqEnc...)
}

func checkCT(ct string) error {
	if len(ct) == 0 || len(ct) > 255 {
		return invalid("content type: 1-255 characters")
	}
	for i := 0; i < len(ct); i++ {
		if ct[i] < 0x20 || ct[i] > 0x7e {
			return invalid("content type: printable ASCII only")
		}
	}
	return nil
}

func header(kind byte, kid string, enc []byte) []byte {
	h := make([]byte, 0, HeaderLen)
	h = append(h, magic[:]...)
	h = append(h, Version, kind)
	k, _ := hex.DecodeString(kid)
	h = append(h, k...)
	return append(h, enc...)
}

func seal(pub []byte, info string, kind byte, aad func(h14 []byte) ([]byte, error), pt []byte) ([]byte, []byte, error) {
	pk, err := kem.NewPublicKey(pub)
	if err != nil {
		return nil, nil, invalid("bad X25519 public key")
	}
	enc, s, err := hpke.NewSender(pk, kdf, aead, []byte(info))
	if err != nil {
		return nil, nil, invalid("seal: " + err.Error())
	}
	h := header(kind, KeyID(pub), enc)
	a, err := aad(h[:14])
	if err != nil {
		return nil, nil, err
	}
	ct, err := s.Seal(a, pt)
	if err != nil {
		return nil, nil, invalid("seal: " + err.Error())
	}
	env := append(h, ct...)
	if len(env) > MaxEnvelope {
		return nil, nil, invalid("envelope too large")
	}
	return env, enc, nil
}

func open(priv *ecdh.PrivateKey, info string, env []byte, aad []byte) ([]byte, error) {
	sk, err := hpke.NewDHKEMPrivateKey(priv)
	if err != nil {
		return nil, invalid("bad private key")
	}
	r, err := hpke.NewRecipient(env[14:46], sk, kdf, aead, []byte(info))
	if err != nil {
		return nil, invalid("bad encapsulated key")
	}
	pt, err := r.Open(aad, env[HeaderLen:])
	if err != nil {
		return nil, invalid("the envelope does not open")
	}
	return pt, nil
}

// Pending is a client's state for one sealed request: it opens exactly that request's answer.
type Pending struct {
	rk     *ecdh.PrivateKey
	reqEnc []byte
}

// SealRequest seals body (of media type contentType) to a node's job key, bound to b, with iat = now.
func SealRequest(jobPub []byte, b Binding, contentType string, body []byte, now time.Time) ([]byte, *Pending, error) {
	if len(jobPub) != 32 {
		return nil, nil, invalid("job key: 32 bytes")
	}
	if err := checkCT(contentType); err != nil {
		return nil, nil, err
	}
	rk, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	pt := make([]byte, 0, 42+len(contentType)+len(body))
	pt = append(pt, 0)
	pt = binary.BigEndian.AppendUint64(pt, uint64(now.Unix()))
	pt = append(pt, rk.PublicKey().Bytes()...)
	pt = append(pt, byte(len(contentType)))
	pt = append(pt, contentType...)
	pt = append(pt, body...)
	env, enc, err := seal(jobPub, infoRequest, KindRequest, b.aad, pt)
	if err != nil {
		return nil, nil, err
	}
	return env, &Pending{rk: rk, reqEnc: enc}, nil
}

// OpenResponse opens the node's sealed answer to this request.
func (p *Pending) OpenResponse(env []byte) (contentType string, body []byte, err error) {
	h, err := ParseHeader(env)
	if err != nil {
		return "", nil, err
	}
	if h.Kind != KindResponse || h.KeyID() != KeyID(p.rk.PublicKey().Bytes()) {
		return "", nil, invalid("not the answer to this request")
	}
	pt, err := open(p.rk, infoResponse, env, responseAAD(env[:14], p.reqEnc))
	if err != nil {
		return "", nil, err
	}
	if len(pt) < 2 || pt[0] != 0 || len(pt) < 2+int(pt[1]) {
		return "", nil, invalid("malformed response plaintext")
	}
	n := int(pt[1])
	return string(pt[2 : 2+n]), pt[2+n:], nil
}

// Request is an opened request on the node.
type Request struct {
	ContentType string
	IssuedAt    time.Time
	Body        []byte
	Enc         []byte // the request's encapsulated key: unique per request (replay guard key)
	rk          []byte
}

// KeyRing is the node's job keys: the current one and, after a rotation, the previous one until it expires.
type KeyRing interface {
	// JobPrivate returns the private job key with this kid, or nil.
	JobPrivate(kid string) *ecdh.PrivateKey
}

// OpenRequest opens a request envelope addressed to one of keys, checking the binding. It does not check
// freshness or replay (ReplayGuard.Check does).
func OpenRequest(keys KeyRing, b Binding, env []byte) (*Request, error) {
	h, err := ParseHeader(env)
	if err != nil {
		return nil, err
	}
	if h.Kind != KindRequest {
		return nil, invalid("not a request envelope")
	}
	priv := keys.JobPrivate(h.KeyID())
	if priv == nil {
		return nil, fmt.Errorf("%w: sealed to job key %s, which this node does not hold", ErrUnknownKey, h.KeyID())
	}
	aad, err := b.aad(env[:14])
	if err != nil {
		return nil, err
	}
	pt, err := open(priv, infoRequest, env, aad)
	if err != nil {
		return nil, err
	}
	if len(pt) < 42 || pt[0] != 0 || len(pt) < 42+int(pt[41]) {
		return nil, invalid("malformed request plaintext")
	}
	n := int(pt[41])
	ct := string(pt[42 : 42+n])
	if err := checkCT(ct); err != nil {
		return nil, err
	}
	return &Request{ContentType: ct, IssuedAt: time.Unix(int64(binary.BigEndian.Uint64(pt[1:9])), 0), Body: pt[42+n:],
		Enc: append([]byte(nil), h.Enc[:]...), rk: pt[9:41]}, nil
}

// SealResponse seals the node's answer to r's response key.
func (r *Request) SealResponse(contentType string, body []byte) ([]byte, error) {
	if err := checkCT(contentType); err != nil {
		return nil, err
	}
	pt := make([]byte, 0, 2+len(contentType)+len(body))
	pt = append(pt, 0, byte(len(contentType)))
	pt = append(pt, contentType...)
	pt = append(pt, body...)
	env, _, err := seal(r.rk, infoResponse, KindResponse, func(h14 []byte) ([]byte, error) { return responseAAD(h14, r.Enc), nil }, pt)
	return env, err
}

// SingleKey is a KeyRing of one key.
type SingleKey struct{ Priv *ecdh.PrivateKey }

// JobPrivate implements KeyRing.
func (k SingleKey) JobPrivate(kid string) *ecdh.PrivateKey {
	if k.Priv != nil && KeyID(k.Priv.PublicKey().Bytes()) == kid {
		return k.Priv
	}
	return nil
}
