// SPDX-License-Identifier: Apache-2.0

package ticket

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
)

// Per-use receipts (docs/DIRECT.md §5). For a priced ticket the hub generates a fresh Ed25519 key pair: the public
// key goes into the signed ticket payload ("rpk"), the private seed only to the client ("receiptKey"); the hub
// keeps neither the seed nor any copy of it. For every direct call the client sends
//
//	X-Use-Receipt: <seq> "." base64url(Ed25519(receipt key, UTF-8 of jti "." seq "." sha256hex(request body)))
//
// The node verifies it against rpk before serving (seq must be the ticket's next unused use, the body hash must
// match) and copies it verbatim into the use's directUsage item; the hub verifies it again before charging. So a
// node cannot invent uses (it has no private key), a buyer cannot get unreceipted service (the node refuses) and a
// buyer cannot deny a receipted use (the signature).

// ReceiptHeader is the request header carrying a use's receipt.
const ReceiptHeader = "X-Use-Receipt"

// ErrReceipt is a missing or invalid receipt for a ticket that requires one (401 invalid_receipt).
var ErrReceipt = errors.New("ticket: invalid receipt")

// BodySha256 is the lower-case hex SHA-256 of a request body, as receipts use it.
func BodySha256(body []byte) string {
	h := sha256.Sum256(body)
	return hex.EncodeToString(h[:])
}

func receiptMessage(jti string, seq int, bodySha256 string) []byte {
	return []byte(jti + "." + strconv.Itoa(seq) + "." + strings.ToLower(bodySha256))
}

// NewReceiptKey returns a fresh receipt key pair: the public key for the payload's rpk and the 32-byte seed for
// the client, both standard base64.
func NewReceiptKey() (rpk, seed string, err error) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		return "", "", err
	}
	return base64.StdEncoding.EncodeToString(pub), base64.StdEncoding.EncodeToString(priv.Seed()), nil
}

// Receipt is the X-Use-Receipt value for use seq of ticket jti with a body whose SHA-256 is bodySha256 (hex),
// signed with the receipt key's 32-byte seed.
func Receipt(seed []byte, jti string, seq int, bodySha256 string) string {
	sig := ed25519.Sign(ed25519.NewKeyFromSeed(seed), receiptMessage(jti, seq, bodySha256))
	return strconv.Itoa(seq) + "." + b64.EncodeToString(sig)
}

// VerifyReceipt checks a receipt for use seq of ticket jti against rpk (standard base64 public key).
func VerifyReceipt(rpk, jti string, seq int, bodySha256, receipt string) bool {
	pub, err := base64.StdEncoding.DecodeString(rpk)
	if err != nil || len(pub) != ed25519.PublicKeySize || len(receipt) > 128 || len(bodySha256) != 64 {
		return false
	}
	s, sig, ok := strings.Cut(receipt, ".")
	if !ok || s != strconv.Itoa(seq) {
		return false
	}
	raw, err := b64.DecodeString(sig)
	if err != nil || len(raw) != ed25519.SignatureSize {
		return false
	}
	return ed25519.Verify(pub, receiptMessage(jti, seq, bodySha256), raw)
}
