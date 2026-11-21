// SPDX-License-Identifier: Apache-2.0

// Package trustupdate implements signed trust updates: a publisher key that nodes already trust adds or removes
// publisher keys, so a node moves to a new key without being paired again (docs/RECIPES.md, *Rotating the
// publisher key with a trust update*).
//
// A trust update is a JSON object:
//
//	{"type":"trustUpdate","schema":1,"serial":2,"prev":1,
//	 "notBefore":"2026-11-19T00:00:00Z","notAfter":"2027-05-18T00:00:00Z",
//	 "add":[{"keyId":"<16 hex>","publicKey":"<base64>","name":"production"}],"remove":["9f5f41fe560113f7"],
//	 "threshold":1,"note":"…",
//	 "signatures":[{"keyId":"<16 hex>","sig":"<base64>"}]}
//
// Every signature covers the RFC 8785 canonical JSON of the document without "signatures" (the same canonical
// form as recipe and manifest signatures). A node applies an update when its serial is above the node's, its prev
// is the node's serial (a node that never applied one accepts any prev), it is inside [notBefore, notAfter), and at
// least threshold distinct keys the node trusts *before* the update signed it: a key the update adds never counts.
// The same rules run on the Linux node (node-linux/internal/trust) and the Android node (trust/TrustUpdate).
package trustupdate

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/signing"
)

// Format constants.
const (
	Type        = "trustUpdate"
	Schema      = 1
	MaxBytes    = 64 << 10
	MaxKeys     = 32 // keys added, removed, signatures, and in a trusted set
	MaxSerial   = 1 << 53
	ClockSkew   = 5 * time.Minute // a node accepts an update this early (clocks drift)
	SigField    = "signatures"
	TimeLayout  = "2006-01-02T15:04:05Z"
	MaxNameLen  = 64
	MaxNoteLen  = 500
	DefaultDays = 180
)

// Errors a node (or the hub) refuses an update with.
var (
	ErrInvalid     = errors.New("invalid trust update")
	ErrStale       = errors.New("trust update is not newer than the applied one (replay or rollback)")
	ErrGap         = errors.New("trust update does not follow the applied one (prev ≠ current serial)")
	ErrNotYet      = errors.New("trust update is not valid yet (notBefore)")
	ErrExpired     = errors.New("trust update has expired (notAfter)")
	ErrUnsigned    = errors.New("trust update is not signed")
	ErrBadSig      = errors.New("trust update signature does not verify (tampered, or signed with another key)")
	ErrUntrusted   = errors.New("trust update is not signed by a trusted publisher key")
	ErrSelfSigned  = errors.New("trust update is signed only by a key it adds")
	ErrThreshold   = errors.New("trust update has fewer trusted signatures than the threshold")
	ErrEmptyResult = errors.New("trust update would leave no trusted publisher key")
)

// Key is a trusted publisher key.
type Key struct {
	KeyID     string `json:"keyId"`
	PublicKey string `json:"publicKey"` // standard base64 of the raw 32 bytes
	Name      string `json:"name,omitempty"`
}

// Update is a parsed, structurally valid trust update (not yet verified).
type Update struct {
	Serial, Prev        int64
	NotBefore, NotAfter time.Time
	Add                 []Key
	Remove              []string
	Threshold           int // 0: unchanged
	Note                string
	Signatures          []signing.Signature
	Doc                 map[string]any // the document as received
}

// State is what a node trusts: its publisher keys, the serial of the last applied update (0: none) and how many
// of its keys must sign the next update (0 is treated as 1).
type State struct {
	Keys      []Key `json:"keys"`
	Serial    int64 `json:"serial"`
	Threshold int   `json:"threshold,omitempty"`
}

// Change is what one applied update did.
type Change struct {
	Serial  int64    `json:"serial"`
	Signers []string `json:"signers"`
	Added   []string `json:"added"`
	Removed []string `json:"removed"`
}

var (
	keyIDRe = regexp.MustCompile(`^[0-9a-f]{16}$`)
	timeRe  = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z$`)
	topKeys = map[string]bool{"type": true, "schema": true, "serial": true, "prev": true, "notBefore": true, "notAfter": true,
		"add": true, "remove": true, "threshold": true, "note": true, SigField: true}
)

func bad(f string, a ...any) error { return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(f, a...)) }

// Parse reads a trust update strictly (duplicate keys and trailing data are refused) and validates its structure.
func Parse(b []byte) (*Update, error) {
	if len(b) > MaxBytes {
		return nil, bad("larger than %d bytes", MaxBytes)
	}
	doc, err := ParseObject(b)
	if err != nil {
		return nil, bad("%v", err)
	}
	return FromDoc(doc)
}

// FromDoc validates a decoded document.
func FromDoc(doc map[string]any) (*Update, error) {
	for k := range doc {
		if !topKeys[k] {
			return nil, bad("unknown field %q", k)
		}
	}
	if doc["type"] != Type {
		return nil, bad(`type must be "trustUpdate"`)
	}
	if v, ok := intField(doc, "schema"); !ok || v != Schema {
		return nil, bad("schema must be 1")
	}
	u := &Update{Doc: doc}
	var ok bool
	if u.Serial, ok = intField(doc, "serial"); !ok || u.Serial < 1 {
		return nil, bad("serial must be an integer ≥ 1")
	}
	if u.Prev, ok = intField(doc, "prev"); !ok || u.Prev < 0 || u.Prev >= u.Serial {
		return nil, bad("prev must be an integer, 0 ≤ prev < serial")
	}
	var err error
	if u.NotBefore, err = timeField(doc, "notBefore"); err != nil {
		return nil, err
	}
	if u.NotAfter, err = timeField(doc, "notAfter"); err != nil {
		return nil, err
	}
	if !u.NotBefore.Before(u.NotAfter) {
		return nil, bad("notBefore must be before notAfter")
	}
	seen := map[string]bool{}
	if raw, has := doc["add"]; has {
		list, ok := raw.([]any)
		if !ok || len(list) > MaxKeys {
			return nil, bad("add must be a list of at most %d keys", MaxKeys)
		}
		for i, e := range list {
			k, err := keyEntry(e)
			if err != nil {
				return nil, bad("add[%d]: %v", i, err)
			}
			if seen[k.KeyID] {
				return nil, bad("add[%d]: key %s listed twice", i, k.KeyID)
			}
			seen[k.KeyID] = true
			u.Add = append(u.Add, k)
		}
	}
	if raw, has := doc["remove"]; has {
		list, ok := raw.([]any)
		if !ok || len(list) > MaxKeys {
			return nil, bad("remove must be a list of at most %d keyIds", MaxKeys)
		}
		rm := map[string]bool{}
		for i, e := range list {
			s, ok := e.(string)
			if !ok || !keyIDRe.MatchString(s) {
				return nil, bad("remove[%d]: want a keyId (16 lowercase hex)", i)
			}
			if seen[s] {
				return nil, bad("remove[%d]: key %s is also added", i, s)
			}
			if rm[s] {
				return nil, bad("remove[%d]: key %s listed twice", i, s)
			}
			rm[s] = true
			u.Remove = append(u.Remove, s)
		}
	}
	if _, has := doc["threshold"]; has {
		v, ok := intField(doc, "threshold")
		if !ok || v < 1 || v > MaxKeys {
			return nil, bad("threshold must be an integer 1..%d", MaxKeys)
		}
		u.Threshold = int(v)
	}
	if len(u.Add) == 0 && len(u.Remove) == 0 && u.Threshold == 0 {
		return nil, bad("nothing to do: add, remove or threshold is required")
	}
	if raw, has := doc["note"]; has {
		s, ok := raw.(string)
		if !ok || len([]rune(s)) > MaxNoteLen {
			return nil, bad("note must be a string of at most %d characters", MaxNoteLen)
		}
		u.Note = s
	}
	if raw, has := doc[SigField]; has {
		list, ok := raw.([]any)
		if !ok || len(list) > MaxKeys {
			return nil, bad("signatures must be a list of at most %d {keyId, sig}", MaxKeys)
		}
		ids := map[string]bool{}
		for i, e := range list {
			m, ok := e.(map[string]any)
			kid, _ := m["keyId"].(string)
			sig, _ := m["sig"].(string)
			if !ok || len(m) != 2 || !keyIDRe.MatchString(kid) || sig == "" {
				return nil, bad("signatures[%d]: want {\"keyId\": <16 lowercase hex>, \"sig\": <base64>}", i)
			}
			if ids[kid] {
				return nil, bad("signatures[%d]: key %s signed twice", i, kid)
			}
			ids[kid] = true
			u.Signatures = append(u.Signatures, signing.Signature{KeyID: kid, Sig: sig})
		}
	}
	return u, nil
}

func keyEntry(e any) (Key, error) {
	m, ok := e.(map[string]any)
	if !ok {
		return Key{}, errors.New(`want {"keyId", "publicKey", "name"}`)
	}
	for k := range m {
		if k != "keyId" && k != "publicKey" && k != "name" {
			return Key{}, fmt.Errorf("unknown field %q", k)
		}
	}
	kid, _ := m["keyId"].(string)
	pk, _ := m["publicKey"].(string)
	pub, err := signing.ParsePublic(pk)
	if err != nil || pk != signing.EncodePublic(pub) {
		return Key{}, errors.New("publicKey: want standard base64 of a 32-byte Ed25519 key")
	}
	if id := signing.KeyID(pub); kid != id {
		return Key{}, fmt.Errorf("keyId %q does not match the public key (its id is %s)", kid, id)
	}
	k := Key{KeyID: kid, PublicKey: pk}
	if raw, has := m["name"]; has {
		s, ok := raw.(string)
		if !ok || len([]rune(s)) > MaxNameLen {
			return Key{}, fmt.Errorf("name: a string of at most %d characters", MaxNameLen)
		}
		k.Name = s
	}
	return k, nil
}

func intField(doc map[string]any, k string) (int64, bool) {
	var f float64
	switch x := doc[k].(type) {
	case json.Number:
		v, err := strconv.ParseFloat(string(x), 64)
		if err != nil {
			return 0, false
		}
		f = v
	case float64:
		f = x
	case int:
		f = float64(x)
	case int64:
		f = float64(x)
	default:
		return 0, false
	}
	if f != math.Trunc(f) || math.Abs(f) > MaxSerial {
		return 0, false
	}
	return int64(f), true
}

func timeField(doc map[string]any, k string) (time.Time, error) {
	s, _ := doc[k].(string)
	if !timeRe.MatchString(s) {
		return time.Time{}, bad("%s must be a UTC time like 2026-11-19T12:00:00Z", k)
	}
	t, err := time.Parse(TimeLayout, s)
	if err != nil {
		return time.Time{}, bad("%s: %v", k, err)
	}
	return t, nil
}

// SignedBytes is the canonical JSON every signature covers: the document without "signatures".
func SignedBytes(doc map[string]any) ([]byte, error) {
	rest := make(map[string]any, len(doc))
	for k, v := range doc {
		if k != SigField {
			rest[k] = v
		}
	}
	return signing.Canonical(rest)
}

// Sign adds (or replaces) priv's signature on doc.
func Sign(doc map[string]any, priv ed25519.PrivateKey) (signing.Signature, error) {
	if _, err := FromDoc(doc); err != nil {
		return signing.Signature{}, err
	}
	c, err := SignedBytes(doc)
	if err != nil {
		return signing.Signature{}, err
	}
	s := signing.Signature{KeyID: signing.KeyID(priv.Public().(ed25519.PublicKey)), Sig: base64.StdEncoding.EncodeToString(ed25519.Sign(priv, c))}
	var out []any
	if list, ok := doc[SigField].([]any); ok {
		for _, e := range list {
			if m, ok := e.(map[string]any); ok && m["keyId"] == s.KeyID {
				continue
			}
			out = append(out, e)
		}
	}
	doc[SigField] = append(out, map[string]any{"keyId": s.KeyID, "sig": s.Sig})
	return s, nil
}

// Signers returns the keyIds in trusted whose signatures verify. A signature by a trusted key that does not verify
// is an error (the document was changed); signatures by other keys are ignored.
func (u *Update) Signers(trusted map[string]ed25519.PublicKey) ([]string, error) {
	if len(u.Signatures) == 0 {
		return nil, ErrUnsigned
	}
	c, err := SignedBytes(u.Doc)
	if err != nil {
		return nil, err
	}
	var ok []string
	for _, s := range u.Signatures {
		pub := trusted[s.KeyID]
		if pub == nil {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(s.Sig)
		if err != nil || len(raw) != ed25519.SignatureSize || !ed25519.Verify(pub, c, raw) {
			return nil, fmt.Errorf("%w (key %s)", ErrBadSig, s.KeyID)
		}
		ok = append(ok, s.KeyID)
	}
	return ok, nil
}

// SignerIDs are the keyIds the update claims as signers.
func (u *Update) SignerIDs() []string {
	out := make([]string, len(u.Signatures))
	for i, s := range u.Signatures {
		out[i] = s.KeyID
	}
	return out
}

// KeyMap parses keys into keyId → public key (entries that do not parse are skipped).
func KeyMap(keys []Key) map[string]ed25519.PublicKey {
	m := map[string]ed25519.PublicKey{}
	for _, k := range keys {
		if pub, err := signing.ParsePublic(k.PublicKey); err == nil {
			m[signing.KeyID(pub)] = pub
		}
	}
	return m
}

// Apply checks u against st at time now and returns the new state. st is not modified.
func Apply(st State, u *Update, now time.Time) (State, Change, error) {
	ch := Change{Serial: u.Serial}
	if u.Serial <= st.Serial {
		return st, ch, fmt.Errorf("%w: serial %d, applied %d", ErrStale, u.Serial, st.Serial)
	}
	if st.Serial > 0 && u.Prev != st.Serial {
		return st, ch, fmt.Errorf("%w: prev %d, applied %d", ErrGap, u.Prev, st.Serial)
	}
	if now.Add(ClockSkew).Before(u.NotBefore) {
		return st, ch, fmt.Errorf("%w: %s", ErrNotYet, u.NotBefore.Format(TimeLayout))
	}
	if !now.Before(u.NotAfter) {
		return st, ch, fmt.Errorf("%w: %s", ErrExpired, u.NotAfter.Format(TimeLayout))
	}
	signers, err := u.Signers(KeyMap(st.Keys))
	if err != nil {
		return st, ch, err
	}
	need := max(st.Threshold, 1)
	if len(signers) < need {
		if len(signers) == 0 {
			for _, id := range u.SignerIDs() {
				for _, a := range u.Add {
					if a.KeyID == id {
						return st, ch, ErrSelfSigned
					}
				}
			}
			return st, ch, fmt.Errorf("%w: signed by %s, trusted %s", ErrUntrusted, strings.Join(u.SignerIDs(), ", "), strings.Join(ids(st.Keys), ", "))
		}
		return st, ch, fmt.Errorf("%w: %d of %d", ErrThreshold, len(signers), need)
	}
	ch.Signers = signers
	rm := map[string]bool{}
	for _, id := range u.Remove {
		rm[id] = true
	}
	next := State{Serial: u.Serial, Threshold: need}
	for _, k := range st.Keys {
		if rm[k.KeyID] {
			ch.Removed = append(ch.Removed, k.KeyID)
			continue
		}
		next.Keys = append(next.Keys, k)
	}
	for _, a := range u.Add {
		dup := false
		for i, k := range next.Keys {
			if k.KeyID == a.KeyID {
				next.Keys[i].Name, dup = a.Name, true
			}
		}
		if !dup {
			next.Keys = append(next.Keys, a)
			ch.Added = append(ch.Added, a.KeyID)
		}
	}
	if len(next.Keys) == 0 {
		return st, ch, ErrEmptyResult
	}
	if len(next.Keys) > MaxKeys {
		return st, ch, bad("more than %d trusted keys", MaxKeys)
	}
	if u.Threshold > 0 {
		next.Threshold = u.Threshold
	}
	if next.Threshold > len(next.Keys) {
		return st, ch, fmt.Errorf("%w: threshold %d with %d keys", ErrThreshold, next.Threshold, len(next.Keys))
	}
	if next.Threshold == 1 {
		next.Threshold = 0
	}
	return next, ch, nil
}

// Outcome is what ApplyChain did with one update.
type Outcome struct {
	Serial int64
	Change *Change // nil when not applied
	Err    error   // nil when applied or already applied
}

// ApplyChain applies the updates (any order; sorted by serial) that are newer than st, one after another.
func ApplyChain(st State, us []*Update, now time.Time) (State, []Outcome) {
	sorted := append([]*Update(nil), us...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Serial < sorted[j].Serial })
	var out []Outcome
	for _, u := range sorted {
		if u.Serial <= st.Serial {
			continue
		}
		next, ch, err := Apply(st, u, now)
		if err != nil {
			out = append(out, Outcome{Serial: u.Serial, Err: err})
			continue
		}
		st = next
		out = append(out, Outcome{Serial: u.Serial, Change: &ch})
	}
	return st, out
}

func ids(keys []Key) []string {
	out := make([]string, len(keys))
	for i, k := range keys {
		out[i] = k.KeyID
	}
	return out
}

// ParseObject parses a JSON object strictly: numbers as json.Number, duplicate keys and trailing data refused.
func ParseObject(b []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	v, err := parseValue(dec, 0)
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

func parseValue(dec *json.Decoder, depth int) (any, error) {
	if depth > 32 {
		return nil, errors.New("nested too deeply")
	}
	t, err := dec.Token()
	if err != nil {
		return nil, err
	}
	d, ok := t.(json.Delim)
	if !ok {
		return t, nil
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
			if m[k], err = parseValue(dec, depth+1); err != nil {
				return nil, err
			}
		}
		_, err := dec.Token()
		return m, err
	case '[':
		a := []any{}
		for dec.More() {
			v, err := parseValue(dec, depth+1)
			if err != nil {
				return nil, err
			}
			a = append(a, v)
		}
		_, err := dec.Token()
		return a, err
	}
	return nil, fmt.Errorf("unexpected %v", d)
}

// New builds an unsigned update document.
func New(serial, prev int64, notBefore, notAfter time.Time, add []Key, remove []string, threshold int, note string) map[string]any {
	doc := map[string]any{"type": Type, "schema": Schema, "serial": serial, "prev": prev,
		"notBefore": notBefore.UTC().Format(TimeLayout), "notAfter": notAfter.UTC().Format(TimeLayout)}
	if len(add) > 0 {
		a := make([]any, len(add))
		for i, k := range add {
			e := map[string]any{"keyId": k.KeyID, "publicKey": k.PublicKey}
			if k.Name != "" {
				e["name"] = k.Name
			}
			a[i] = e
		}
		doc["add"] = a
	}
	if len(remove) > 0 {
		r := make([]any, len(remove))
		for i, id := range remove {
			r[i] = id
		}
		doc["remove"] = r
	}
	if threshold > 0 {
		doc["threshold"] = threshold
	}
	if note != "" {
		doc["note"] = note
	}
	return doc
}

// Canonical is the canonical JSON of the whole document (signatures included), the form the hub stores and sends.
func (u *Update) Canonical() []byte {
	b, _ := signing.Canonical(u.Doc)
	return b
}

// CheckNext is the hub's gate before it stores u after the chain it already holds (sorted by serial): u must follow
// the last stored update (prev = its serial, 0 for the first), must not have expired, and must carry a valid
// signature by a key the hub trusts (hubKeys) or one the stored chain added. The nodes enforce the full rules
// (their own trusted set and threshold); this only keeps obviously useless or forged updates off the hub.
func CheckNext(chain []*Update, hubKeys map[string]ed25519.PublicKey, u *Update, now time.Time) error {
	var last int64
	known := map[string]ed25519.PublicKey{}
	for id, k := range hubKeys {
		known[id] = k
	}
	for _, c := range chain {
		if c.Serial > last {
			last = c.Serial
		}
		for id, k := range KeyMap(c.Add) {
			known[id] = k
		}
	}
	if u.Prev != last || u.Serial <= last {
		return fmt.Errorf("%w: the next update must have prev %d and a serial above it (got serial %d, prev %d)", ErrGap, last, u.Serial, u.Prev)
	}
	if !now.Before(u.NotAfter) {
		return ErrExpired
	}
	signers, err := u.Signers(known)
	if err != nil {
		return err
	}
	if len(signers) == 0 {
		return fmt.Errorf("%w: signed by %s", ErrUntrusted, strings.Join(u.SignerIDs(), ", "))
	}
	return nil
}
