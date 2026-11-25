// SPDX-License-Identifier: Apache-2.0

// Package trust verifies publisher signatures on recipes and model package manifests (docs/RECIPES.md, *Signing*):
// Ed25519 over the RFC 8785 canonical JSON of the document without its top-level "signature" field. It mirrors
// the hub (server/internal/signing) and the Android node (trust/CanonicalJson, TrustedPublishers) byte for byte;
// the cross-implementation vector in testdata proves it.
package trust

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf16"
	"unicode/utf8"
)

// Errors.
var (
	ErrUnsigned   = errors.New("not signed (no signature field)")
	ErrUnknownKey = errors.New("signed with a key that is not trusted")
	ErrBadSig     = errors.New("signature does not verify (tampered, or signed with another key)")
)

// KeyID is the first 16 hex characters of SHA-256 of the raw 32-byte public key.
func KeyID(pub ed25519.PublicKey) string {
	s := sha256.Sum256(pub)
	return hex.EncodeToString(s[:8])
}

// ParsePublic reads a public key: base64 (standard or URL, padded or not) or hex of 32 bytes, "#" comment lines
// and whitespace ignored.
func ParsePublic(s string) (ed25519.PublicKey, error) {
	var lines []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
			lines = append(lines, l)
		}
	}
	v := strings.Join(lines, "")
	if len(v) == 64 {
		if b, err := hex.DecodeString(v); err == nil {
			return ed25519.PublicKey(b), nil
		}
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(v); err == nil && len(b) == ed25519.PublicKeySize {
			return ed25519.PublicKey(b), nil
		}
	}
	return nil, errors.New("public key: want base64 or hex of 32 bytes")
}

// Key is a trusted publisher key as stored in the node's config and sent by the hub.
type Key struct {
	KeyID     string `json:"keyId"`
	PublicKey string `json:"publicKey"` // standard base64 of the raw key
	Name      string `json:"name,omitempty"`
}

// Keyring is a set of trusted publisher keys by keyId. It is safe for concurrent use; Replace swaps the whole set
// (an applied trust update).
type Keyring struct {
	mu   sync.RWMutex
	keys map[string]ed25519.PublicKey
}

// NewKeyring parses keys; a key whose keyId does not match its public key is an error.
func NewKeyring(keys []Key) (*Keyring, error) {
	m, err := keyMap(keys)
	if err != nil {
		return nil, err
	}
	return &Keyring{keys: m}, nil
}

func keyMap(keys []Key) (map[string]ed25519.PublicKey, error) {
	m := map[string]ed25519.PublicKey{}
	for _, e := range keys {
		pub, err := ParsePublic(e.PublicKey)
		if err != nil {
			return nil, fmt.Errorf("key %s: %w", e.KeyID, err)
		}
		if id := KeyID(pub); e.KeyID != "" && !strings.EqualFold(id, e.KeyID) {
			return nil, fmt.Errorf("key %s: keyId does not match the public key (that is %s)", e.KeyID, id)
		}
		m[KeyID(pub)] = pub
	}
	return m, nil
}

// Replace makes keys the trusted set.
func (k *Keyring) Replace(keys []Key) error {
	m, err := keyMap(keys)
	if err != nil {
		return err
	}
	k.mu.Lock()
	k.keys = m
	k.mu.Unlock()
	return nil
}

func (k *Keyring) get(id string) ed25519.PublicKey {
	if k == nil {
		return nil
	}
	k.mu.RLock()
	defer k.mu.RUnlock()
	return k.keys[id]
}

// Has reports whether keyId is trusted.
func (k *Keyring) Has(id string) bool { return k.get(strings.ToLower(id)) != nil }

// IDs are the trusted keyIds, sorted.
func (k *Keyring) IDs() []string {
	var out []string
	if k != nil {
		k.mu.RLock()
		for id := range k.keys {
			out = append(out, id)
		}
		k.mu.RUnlock()
	}
	sort.Strings(out)
	return out
}

// Len is the number of keys.
func (k *Keyring) Len() int {
	if k == nil {
		return 0
	}
	k.mu.RLock()
	defer k.mu.RUnlock()
	return len(k.keys)
}

// Verify checks doc's signature and returns the signing keyId.
func (k *Keyring) Verify(doc map[string]any) (string, error) {
	c, kid, sig, err := signedPayload(doc)
	if err != nil {
		return "", err
	}
	if kid == "" {
		return "", ErrUnsigned
	}
	pub := k.get(strings.ToLower(kid))
	if pub == nil {
		return kid, fmt.Errorf("%w: keyId %s", ErrUnknownKey, kid)
	}
	raw, err := base64.StdEncoding.DecodeString(sig)
	if err != nil {
		if raw, err = base64.RawStdEncoding.DecodeString(sig); err != nil {
			return kid, errors.New("signature: sig is not base64")
		}
	}
	if len(raw) != ed25519.SignatureSize || !ed25519.Verify(pub, c, raw) {
		return kid, ErrBadSig
	}
	return kid, nil
}

// VerifyJSON parses b strictly and verifies it; it returns the document too.
func (k *Keyring) VerifyJSON(b []byte) (map[string]any, string, error) {
	doc, err := ParseObject(b)
	if err != nil {
		return nil, "", err
	}
	kid, err := k.Verify(doc)
	return doc, kid, err
}

// SignedBytes is the canonical JSON a signature covers (doc without "signature").
func SignedBytes(doc map[string]any) ([]byte, error) {
	c, _, _, err := signedPayload(doc)
	return c, err
}

func signedPayload(doc map[string]any) (canon []byte, keyID, sig string, err error) {
	if raw, ok := doc["signature"]; ok {
		m, ok := raw.(map[string]any)
		if !ok {
			return nil, "", "", errors.New("signature: must be an object {keyId, sig}")
		}
		keyID, _ = m["keyId"].(string)
		sig, _ = m["sig"].(string)
		if keyID == "" || sig == "" {
			return nil, "", "", errors.New("signature: keyId and sig are required strings")
		}
	}
	rest := make(map[string]any, len(doc))
	for k, v := range doc {
		if k != "signature" {
			rest[k] = v
		}
	}
	canon, err = Canonical(rest)
	return canon, keyID, sig, err
}

// ParseObject parses a JSON object strictly: numbers kept as json.Number, duplicate keys and trailing data
// rejected (a duplicate key would let two parsers see different documents under one signature).
func ParseObject(b []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	v, err := parseValue(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("trailing data after the JSON value")
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("document must be a JSON object")
	}
	return m, nil
}

func parseValue(dec *json.Decoder) (any, error) {
	t, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch d := t.(type) {
	case json.Delim:
		switch d {
		case '{':
			m := map[string]any{}
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				k, _ := kt.(string)
				if _, dup := m[k]; dup {
					return nil, fmt.Errorf("duplicate key %q", k)
				}
				v, err := parseValue(dec)
				if err != nil {
					return nil, err
				}
				m[k] = v
			}
			if _, err := dec.Token(); err != nil { // '}'
				return nil, err
			}
			return m, nil
		case '[':
			a := []any{}
			for dec.More() {
				v, err := parseValue(dec)
				if err != nil {
					return nil, err
				}
				a = append(a, v)
			}
			if _, err := dec.Token(); err != nil { // ']'
				return nil, err
			}
			return a, nil
		}
		return nil, fmt.Errorf("unexpected %v", d)
	default:
		return t, nil // string, json.Number, bool, nil
	}
}

// Canonical serialises a tree from ParseObject (or plain Go maps/slices/numbers) as RFC 8785 canonical JSON.
func Canonical(v any) ([]byte, error) {
	var b bytes.Buffer
	if err := writeCanonical(&b, v); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

func writeCanonical(b *bytes.Buffer, v any) error {
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		b.WriteString(strconv.FormatBool(x))
	case string:
		writeString(b, x)
	case json.Number:
		f, err := strconv.ParseFloat(string(x), 64)
		if err != nil {
			return fmt.Errorf("number %q: %w", x, err)
		}
		return writeNumber(b, f)
	case float64:
		return writeNumber(b, x)
	case int:
		return writeNumber(b, float64(x))
	case int64:
		return writeNumber(b, float64(x))
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return lessUTF16(keys[i], keys[j]) })
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			writeString(b, k)
			b.WriteByte(':')
			if err := writeCanonical(b, x[k]); err != nil {
				return err
			}
		}
		b.WriteByte('}')
	case []any:
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			if err := writeCanonical(b, e); err != nil {
				return err
			}
		}
		b.WriteByte(']')
	default:
		return fmt.Errorf("canonical JSON: unsupported value of type %T", v)
	}
	return nil
}

func lessUTF16(a, b string) bool {
	ua, ub := utf16.Encode([]rune(a)), utf16.Encode([]rune(b))
	for i := 0; i < len(ua) && i < len(ub); i++ {
		if ua[i] != ub[i] {
			return ua[i] < ub[i]
		}
	}
	return len(ua) < len(ub)
}

func writeString(b *bytes.Buffer, s string) {
	b.WriteByte('"')
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\b':
			b.WriteString(`\b`)
		case r == '\f':
			b.WriteString(`\f`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20:
			fmt.Fprintf(b, `\u%04x`, r)
		case r == utf8.RuneError && size == 1:
			b.WriteString("�")
		default:
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	b.WriteByte('"')
}

// writeNumber is the ECMAScript Number-to-string form (RFC 8785 §3.2.2.3).
func writeNumber(b *bytes.Buffer, f float64) error {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return errors.New("canonical JSON: NaN and Infinity are not allowed")
	}
	if f == 0 {
		b.WriteByte('0')
		return nil
	}
	if abs := math.Abs(f); abs >= 1e21 || abs < 1e-6 {
		s := strconv.FormatFloat(f, 'e', -1, 64)
		mant, exp, _ := strings.Cut(s, "e")
		sign := exp[0]
		exp = strings.TrimLeft(exp[1:], "0")
		if exp == "" {
			exp = "0"
		}
		b.WriteString(mant + "e" + string(sign) + exp)
		return nil
	}
	b.WriteString(strconv.FormatFloat(f, 'f', -1, 64))
	return nil
}
