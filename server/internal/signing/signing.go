// SPDX-License-Identifier: Apache-2.0

// Package signing signs and verifies recipes and model package manifests with Ed25519 publisher keys
// (docs/RECIPES.md, "Signing").
//
// A signature covers the canonical JSON of the document without its "signature" field: RFC 8785 (JCS) style,
// object keys sorted (by UTF-16 code units, which equals byte order for ASCII keys), no insignificant whitespace,
// UTF-8, strings escaped only where JSON requires it, numbers in their shortest round-trip form. The signed
// document carries {"signature": {"keyId": "<16 hex>", "sig": "<base64 of the 64-byte signature>"}}; keyId is the
// first 16 hex characters of SHA-256 of the raw 32-byte public key.
package signing

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf16"
	"unicode/utf8"
)

// SignatureField is the top-level field that holds the signature.
const SignatureField = "signature"

// Signature is the value of the "signature" field.
type Signature struct {
	KeyID string `json:"keyId"`
	Sig   string `json:"sig"`
}

// Errors.
var (
	ErrUnsigned   = errors.New("not signed (no signature field)")
	ErrUnknownKey = errors.New("signed with a key that is not trusted")
	ErrBadSig     = errors.New("signature does not verify (tampered, or signed with another key)")
)

// KeyID is the first 16 hex characters of SHA-256 of the raw public key.
func KeyID(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:8])
}

// GenerateKey makes a new publisher key pair.
func GenerateKey() (ed25519.PublicKey, ed25519.PrivateKey, error) {
	return ed25519.GenerateKey(rand.Reader)
}

// EncodePublic is the public key file format: standard base64 of the 32 raw bytes.
func EncodePublic(pub ed25519.PublicKey) string { return base64.StdEncoding.EncodeToString(pub) }

// EncodePrivate is the private key file format: standard base64 of the 32-byte seed.
func EncodePrivate(priv ed25519.PrivateKey) string {
	return base64.StdEncoding.EncodeToString(priv.Seed())
}

// ParsePublic reads a public key: base64 (standard or URL, padded or not) or hex of 32 bytes, surrounding
// whitespace and "#" comment lines ignored.
func ParsePublic(s string) (ed25519.PublicKey, error) {
	b, err := decodeKey(s)
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, errors.New("public key: want base64 or hex of 32 bytes")
	}
	return ed25519.PublicKey(b), nil
}

// ParsePrivate reads a private key: base64 or hex of the 32-byte seed (or of the 64-byte expanded key).
func ParsePrivate(s string) (ed25519.PrivateKey, error) {
	b, err := decodeKey(s)
	if err != nil {
		return nil, errors.New("private key: want base64 or hex of a 32-byte seed")
	}
	switch len(b) {
	case ed25519.SeedSize:
		return ed25519.NewKeyFromSeed(b), nil
	case ed25519.PrivateKeySize:
		return ed25519.PrivateKey(b), nil
	}
	return nil, errors.New("private key: want base64 or hex of a 32-byte seed")
}

func decodeKey(s string) ([]byte, error) {
	var lines []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
			lines = append(lines, l)
		}
	}
	v := strings.Join(lines, "")
	if len(v) == 64 {
		if b, err := hex.DecodeString(v); err == nil {
			return b, nil
		}
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(v); err == nil {
			return b, nil
		}
	}
	return nil, errors.New("not base64 or hex")
}

// ReadPrivateFile and ReadPublicFile load key files.
func ReadPrivateFile(path string) (ed25519.PrivateKey, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParsePrivate(string(b))
}

// ReadPublicFile loads a public key file.
func ReadPublicFile(path string) (ed25519.PublicKey, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParsePublic(string(b))
}

// Keyring is a set of trusted publisher public keys by keyId. The zero value trusts nothing. It is safe for
// concurrent use; Set swaps the whole set (the hub's effective trust after a trust update).
type Keyring struct {
	mu   sync.RWMutex
	keys map[string]ed25519.PublicKey
}

// Set makes keys the trusted set.
func (k *Keyring) Set(keys map[string]ed25519.PublicKey) {
	m := make(map[string]ed25519.PublicKey, len(keys))
	for _, p := range keys {
		m[KeyID(p)] = p
	}
	k.mu.Lock()
	k.keys = m
	k.mu.Unlock()
}

// Has reports whether keyId is trusted.
func (k *Keyring) Has(keyID string) bool { return k.get(keyID) != nil }

// Keys is a copy of the trusted set, keyId → key.
func (k *Keyring) Keys() map[string]ed25519.PublicKey {
	out := map[string]ed25519.PublicKey{}
	if k == nil {
		return out
	}
	k.mu.RLock()
	defer k.mu.RUnlock()
	for id, p := range k.keys {
		out[id] = p
	}
	return out
}

func (k *Keyring) get(keyID string) ed25519.PublicKey {
	if k == nil {
		return nil
	}
	k.mu.RLock()
	defer k.mu.RUnlock()
	return k.keys[strings.ToLower(keyID)]
}

// NewKeyring trusts the given keys.
func NewKeyring(keys ...ed25519.PublicKey) *Keyring {
	k := &Keyring{keys: map[string]ed25519.PublicKey{}}
	for _, p := range keys {
		k.Add(p)
	}
	return k
}

// Add trusts pub and returns its keyId.
func (k *Keyring) Add(pub ed25519.PublicKey) string {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.keys == nil {
		k.keys = map[string]ed25519.PublicKey{}
	}
	id := KeyID(pub)
	k.keys[id] = pub
	return id
}

// IDs lists the trusted keyIds, sorted.
func (k *Keyring) IDs() []string {
	if k == nil {
		return nil
	}
	k.mu.RLock()
	defer k.mu.RUnlock()
	out := make([]string, 0, len(k.keys))
	for id := range k.keys {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// PublicKeys returns keyId → base64 public key.
func (k *Keyring) PublicKeys() map[string]string {
	out := map[string]string{}
	if k == nil {
		return out
	}
	k.mu.RLock()
	defer k.mu.RUnlock()
	for id, p := range k.keys {
		out[id] = EncodePublic(p)
	}
	return out
}

// Len is the number of trusted keys.
func (k *Keyring) Len() int {
	if k == nil {
		return 0
	}
	k.mu.RLock()
	defer k.mu.RUnlock()
	return len(k.keys)
}

// Decode parses JSON into a generic tree (objects map[string]any, numbers json.Number) for Canonical. A duplicate
// key is refused, as on the node (trust.ParseObject) and in the app (CanonicalJson): with last-wins parsing,
// {"id":"evil","id":"good",…} would canonicalise to the signed bytes of {"id":"good",…} while a first-wins reader
// saw "evil" under the same signature.
func Decode(b []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	v, err := decodeValue(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF { // not dec.More(): it is false before a stray } or ]
		return nil, errors.New("trailing data after the JSON value")
	}
	return v, nil
}

func decodeValue(dec *json.Decoder) (any, error) {
	t, err := dec.Token()
	if err != nil {
		return nil, err
	}
	d, ok := t.(json.Delim)
	if !ok {
		return t, nil // string, json.Number, bool, nil
	}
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
			if m[k], err = decodeValue(dec); err != nil {
				return nil, err
			}
		}
		_, err := dec.Token() // '}'
		return m, err
	case '[':
		a := []any{}
		for dec.More() {
			v, err := decodeValue(dec)
			if err != nil {
				return nil, err
			}
			a = append(a, v)
		}
		_, err := dec.Token() // ']'
		return a, err
	}
	return nil, fmt.Errorf("unexpected %v", d)
}

// Canonical serialises a generic tree (from Decode, or from YAML converted with Normalize) canonically.
func Canonical(v any) ([]byte, error) {
	var b bytes.Buffer
	if err := writeCanonical(&b, v); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// CanonicalJSON is Canonical(Decode(b)).
func CanonicalJSON(b []byte) ([]byte, error) {
	v, err := Decode(b)
	if err != nil {
		return nil, err
	}
	return Canonical(v)
}

func writeCanonical(b *bytes.Buffer, v any) error {
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if x {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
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
	case float32:
		return writeNumber(b, float64(x))
	case int:
		return writeNumber(b, float64(x))
	case int64:
		return writeNumber(b, float64(x))
	case uint64:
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
			b.WriteString("�") // invalid UTF-8 becomes U+FFFD, as encoding/json does
		default:
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	b.WriteByte('"')
}

// writeNumber uses the ECMAScript Number-to-string form (RFC 8785 §3.2.2.3): integers without a fraction or
// exponent, 1e21 and above / below 1e-6 in exponent form without leading zeros ("1e+21", "1e-7").
func writeNumber(b *bytes.Buffer, f float64) error {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return errors.New("canonical JSON: NaN and Infinity are not allowed")
	}
	if f == 0 {
		b.WriteByte('0') // also -0
		return nil
	}
	abs := math.Abs(f)
	if abs >= 1e21 || abs < 1e-6 {
		s := strconv.FormatFloat(f, 'e', -1, 64) // 1e+21, 1.5e-07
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

// payload strips the signature from a document (a generic object) and returns its canonical bytes and the
// signature (nil if absent).
func payload(doc map[string]any) ([]byte, *Signature, error) {
	var sig *Signature
	if raw, ok := doc[SignatureField]; ok {
		m, ok := raw.(map[string]any)
		if !ok {
			return nil, nil, errors.New("signature: must be an object {keyId, sig}")
		}
		kid, _ := m["keyId"].(string)
		s, _ := m["sig"].(string)
		if kid == "" || s == "" {
			return nil, nil, errors.New("signature: keyId and sig are required strings")
		}
		sig = &Signature{KeyID: kid, Sig: s}
	}
	rest := make(map[string]any, len(doc))
	for k, v := range doc {
		if k != SignatureField {
			rest[k] = v
		}
	}
	c, err := Canonical(rest)
	return c, sig, err
}

// Sign sets doc["signature"] for priv and returns the signature.
func Sign(doc map[string]any, priv ed25519.PrivateKey) (Signature, error) {
	c, _, err := payload(doc)
	if err != nil {
		return Signature{}, err
	}
	sig := Signature{KeyID: KeyID(priv.Public().(ed25519.PublicKey)), Sig: base64.StdEncoding.EncodeToString(ed25519.Sign(priv, c))}
	doc[SignatureField] = map[string]any{"keyId": sig.KeyID, "sig": sig.Sig}
	return sig, nil
}

// Verify checks doc's signature against the keyring and returns the signing keyId.
func (k *Keyring) Verify(doc map[string]any) (string, error) {
	c, sig, err := payload(doc)
	if err != nil {
		return "", err
	}
	if sig == nil {
		return "", ErrUnsigned
	}
	pub := k.get(sig.KeyID)
	if pub == nil {
		return sig.KeyID, fmt.Errorf("%w: keyId %s", ErrUnknownKey, sig.KeyID)
	}
	raw, err := base64.StdEncoding.DecodeString(sig.Sig)
	if err != nil {
		if raw, err = base64.RawStdEncoding.DecodeString(sig.Sig); err != nil {
			return sig.KeyID, errors.New("signature: sig is not base64")
		}
	}
	if len(raw) != ed25519.SignatureSize || !ed25519.Verify(pub, c, raw) {
		return sig.KeyID, ErrBadSig
	}
	return sig.KeyID, nil
}

// VerifyJSON decodes b (a JSON object) and verifies it.
func (k *Keyring) VerifyJSON(b []byte) (string, error) {
	v, err := Decode(b)
	if err != nil {
		return "", err
	}
	m, ok := v.(map[string]any)
	if !ok {
		return "", errors.New("document must be a JSON object")
	}
	return k.Verify(m)
}

// Normalize converts a tree decoded from YAML (or any Go values) to the JSON data model Canonical accepts:
// map[any]any keys become strings, integers and floats become float64 / json.Number. Non-string map keys are an
// error.
func Normalize(v any) (any, error) {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			n, err := Normalize(e)
			if err != nil {
				return nil, err
			}
			out[k] = n
		}
		return out, nil
	case map[any]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			ks, ok := k.(string)
			if !ok {
				return nil, fmt.Errorf("map key %v: keys must be strings", k)
			}
			n, err := Normalize(e)
			if err != nil {
				return nil, err
			}
			out[ks] = n
		}
		return out, nil
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			n, err := Normalize(e)
			if err != nil {
				return nil, err
			}
			out[i] = n
		}
		return out, nil
	case int:
		return json.Number(strconv.Itoa(x)), nil
	case int64:
		return json.Number(strconv.FormatInt(x, 10)), nil
	case uint64:
		return json.Number(strconv.FormatUint(x, 10)), nil
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return nil, errors.New("NaN and Infinity are not allowed")
		}
		return x, nil
	case nil, bool, string, json.Number:
		return x, nil
	}
	return nil, fmt.Errorf("unsupported value of type %T", v)
}
