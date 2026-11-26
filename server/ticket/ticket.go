// SPDX-License-Identifier: Apache-2.0

// Package ticket is the hub-signed access token of DIRECT connections (docs/DIRECT.md): a client asks the hub
// (POST /v1/route) for the nearest node, gets a short-lived ticket, and presents it to that node on the LAN. The
// node verifies the ticket offline with the hub's ticket public key from the WebSocket welcome.
//
// Format (compact, URL-safe):
//
//	base64url(payload JSON) "." base64url(Ed25519 signature over the payload bytes)
//
// base64url is RFC 4648 §5 without padding. The signature covers the exact payload bytes as transmitted (after
// base64url decoding), so verifiers never re-serialise JSON. The package has no dependencies outside the
// standard library so other implementations (the Android node, client libraries) can mirror it; the test vectors
// in docs/DIRECT.md are checked by this package's tests.
package ticket

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Version is the payload format version ("v").
const Version = 1

// Lifetime is how long a ticket is valid after it is issued (exp = iat + 60).
const Lifetime = 60 * time.Second

// Skew is the clock difference a verifier tolerates on iat and exp.
const Skew = 30 * time.Second

// MaxLen bounds a token's length; longer strings are rejected before decoding.
const MaxLen = 2048

// Payload is the signed content. Field order is the JSON order the hub emits (verifiers must not depend on it).
type Payload struct {
	V     int    `json:"v"`
	Kid   string `json:"kid"`   // ticket key id (KeyID of the signing key)
	Sub   string `json:"sub"`   // client key id (decimal)
	Cn    string `json:"cn"`    // client key name
	Node  string `json:"node"`  // node name the ticket is for
	Model string `json:"model"` // model id
	Ver   string `json:"ver"`   // model version
	Jti   string `json:"jti"`   // random 16 bytes, hex
	Iat   int64  `json:"iat"`   // issued at, unix seconds
	Exp   int64  `json:"exp"`   // expires, unix seconds (iat + 60)
	// Optional (absent in single-use, unpriced tickets; verifiers ignore fields they do not know):
	Uses    int    `json:"uses,omitempty"`    // requests the ticket is good for within its lifetime (absent = 1)
	Price   int64  `json:"price,omitempty"`   // agreed price per use in micro-credits (docs/MARKETPLACE.md)
	Listing int64  `json:"listing,omitempty"` // the marketplace listing the price comes from
	Rpk     string `json:"rpk,omitempty"`     // receipt public key (base64 Ed25519): every use needs a receipt signed by it
	// OtherOwner: the client key belongs to another owner than the node (a group share or the market). A node whose
	// revocation list is missing or stale refuses such tickets (docs/REVOCATION.md).
	// The hub always sets it (nil only in old tickets and the fixed vectors): a node with a list treats a missing
	// field as true.
	OtherOwner *bool `json:"otherOwner,omitempty"`
}

// MaxUses bounds a ticket's uses (what the Android node accepts; the hub issues at most direct.ticketUses ≤ 1000).
const MaxUses = 10000

// AllowedUses is p.Uses, or 1 when absent.
func (p Payload) AllowedUses() int {
	if p.Uses <= 0 {
		return 1
	}
	return p.Uses
}

// Verification errors.
var (
	ErrMalformed  = errors.New("ticket: malformed")
	ErrUnknownKey = errors.New("ticket: unknown key id")
	ErrSignature  = errors.New("ticket: bad signature")
	ErrVersion    = errors.New("ticket: unsupported version")
	ErrExpired    = errors.New("ticket: expired")
	ErrNotYet     = errors.New("ticket: issued in the future")
	ErrWrongNode  = errors.New("ticket: issued for another node")
	ErrWrongModel = errors.New("ticket: issued for another model")
	ErrReplay     = errors.New("ticket: already used")
)

var b64 = base64.RawURLEncoding

// KeyID is the first 16 hex characters of SHA-256 of the raw 32-byte public key (as for publisher keys).
func KeyID(pub ed25519.PublicKey) string {
	h := sha256.Sum256(pub)
	return hex.EncodeToString(h[:])[:16]
}

// NewJTI returns 16 random bytes in hex.
func NewJTI() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// Sign encodes p and signs it with priv. p.Kid should be KeyID(priv.Public()).
func Sign(priv ed25519.PrivateKey, p Payload) (string, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return "", errors.New("ticket: bad private key")
	}
	body, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	sig := ed25519.Sign(priv, body)
	return b64.EncodeToString(body) + "." + b64.EncodeToString(sig), nil
}

// Parse splits and decodes a token without checking its signature or claims.
func Parse(token string) (p Payload, body, sig []byte, err error) {
	if len(token) == 0 || len(token) > MaxLen {
		return p, nil, nil, ErrMalformed
	}
	a, c, ok := strings.Cut(token, ".")
	if !ok || strings.Contains(c, ".") {
		return p, nil, nil, ErrMalformed
	}
	if body, err = b64.DecodeString(a); err != nil {
		return p, nil, nil, ErrMalformed
	}
	if sig, err = b64.DecodeString(c); err != nil || len(sig) != ed25519.SignatureSize {
		return p, nil, nil, ErrMalformed
	}
	if err = json.Unmarshal(body, &p); err != nil {
		return p, nil, nil, ErrMalformed
	}
	return p, body, sig, nil
}

// Verify checks a token's signature against keys (key id → public key) and its version, kid and validity window
// (iat - Skew ≤ now ≤ exp + Skew). It does not check node, model or replay: see Verifier.
func Verify(token string, keys map[string]ed25519.PublicKey, now time.Time) (Payload, error) {
	p, body, sig, err := Parse(token)
	if err != nil {
		return p, err
	}
	pub, ok := keys[p.Kid]
	if !ok || len(pub) != ed25519.PublicKeySize {
		return p, ErrUnknownKey
	}
	if !ed25519.Verify(pub, body, sig) {
		return p, ErrSignature
	}
	if p.V != Version {
		return p, ErrVersion
	}
	if p.Jti == "" || p.Node == "" || p.Model == "" || p.Exp <= p.Iat || p.Uses < 0 || p.Uses > MaxUses {
		return p, ErrMalformed
	}
	t := now.Unix()
	sk := int64(Skew / time.Second)
	if t > p.Exp+sk {
		return p, ErrExpired
	}
	if t < p.Iat-sk {
		return p, ErrNotYet
	}
	return p, nil
}

// Verifier is what a node runs: signature, claims, node == self, model == the request's, and at most "uses" requests
// per jti (1 when absent). Safe for concurrent use.
type Verifier struct {
	Node string                       // this node's name (the hub's "node" in welcome)
	Keys map[string]ed25519.PublicKey // trusted ticket keys by key id
	Now  func() time.Time             // nil = time.Now

	mu   sync.Mutex
	seen map[string]*seenTicket
}

type seenTicket struct {
	exp  int64
	used int
}

// MaxSeen bounds the replay cache; beyond it new tickets are refused until old ones expire.
const MaxSeen = 100000

// Verify checks token for a request to model and consumes one use of its jti.
func (v *Verifier) Verify(token, model string) (Payload, error) {
	p, _, err := v.Use(token, model)
	return p, err
}

// Use is Verify that also returns the use's sequence number (1 … uses), which the node reports as "seq" in
// directUsage. A ticket with "rpk" needs a receipt: use UseWithReceipt.
func (v *Verifier) Use(token, model string) (Payload, int, error) {
	return v.UseWithReceipt(token, model, "", "")
}

// UseWithReceipt checks token for a request to model and, when the ticket has "rpk", the request's X-Use-Receipt
// (receipt) for the ticket's next unused use over the body's SHA-256 (bodySha256, hex): a missing or wrong
// receipt is ErrReceipt and consumes nothing. It returns the use's sequence number.
func (v *Verifier) UseWithReceipt(token, model, receipt, bodySha256 string) (Payload, int, error) {
	now := time.Now()
	if v.Now != nil {
		now = v.Now()
	}
	p, err := Verify(token, v.Keys, now)
	if err != nil {
		return p, 0, err
	}
	if p.Node != v.Node {
		return p, 0, ErrWrongNode
	}
	if p.Model != model {
		return p, 0, ErrWrongModel
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.seen == nil {
		v.seen = map[string]*seenTicket{}
	}
	t := now.Unix()
	sk := int64(Skew / time.Second)
	if len(v.seen) >= MaxSeen/2 {
		for j, st := range v.seen {
			if t > st.exp+sk {
				delete(v.seen, j)
			}
		}
	}
	st := v.seen[p.Jti]
	if st != nil && st.used >= p.AllowedUses() {
		return p, 0, ErrReplay
	}
	if p.Rpk != "" {
		next := 1
		if st != nil {
			next = st.used + 1
		}
		if !VerifyReceipt(p.Rpk, p.Jti, next, bodySha256, receipt) {
			return p, 0, ErrReceipt
		}
	}
	if st == nil {
		if len(v.seen) >= MaxSeen {
			return p, 0, fmt.Errorf("%w (replay cache full)", ErrReplay)
		}
		st = &seenTicket{exp: p.Exp}
		v.seen[p.Jti] = st
	}
	st.used++
	return p, st.used, nil
}
