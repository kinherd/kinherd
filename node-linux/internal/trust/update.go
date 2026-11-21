// SPDX-License-Identifier: Apache-2.0

// Trust updates (docs/RECIPES.md, *Rotating the publisher key with a trust update*): a publisher key this node
// already trusts adds or removes publisher keys, so the node moves to a new key without being paired again. This is
// the hub's server/internal/trustupdate (and the Android node's trust/TrustUpdate) rule for rule; the shared vector
// testdata/trust-update-vector.json proves the three agree.
//
// A node applies an update when its serial is above the node's, its prev is the node's serial (a node that never
// applied one accepts any prev), it is inside [notBefore, notAfter) (notBefore with 5 minutes of clock skew), and at
// least threshold distinct keys the node trusts *before* the update signed it: a key the update adds never counts.
package trust

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Trust update format constants.
const (
	UpdateType     = "trustUpdate"
	UpdateSchema   = 1
	MaxUpdateBytes = 64 << 10
	MaxKeys        = 32 // keys added, removed, signatures, and in a trusted set
	MaxSerial      = 1 << 53
	ClockSkew      = 5 * time.Minute // a node accepts an update this early (clocks drift)
	SigField       = "signatures"
	TimeLayout     = "2006-01-02T15:04:05Z"
	MaxNameLen     = 64
	MaxNoteLen     = 500
)

// Errors a trust update is refused with.
var (
	ErrUpdateInvalid     = errors.New("invalid trust update")
	ErrUpdateStale       = errors.New("trust update is not newer than the applied one (replay or rollback)")
	ErrUpdateGap         = errors.New("trust update does not follow the applied one (prev ≠ current serial)")
	ErrUpdateNotYet      = errors.New("trust update is not valid yet (notBefore)")
	ErrUpdateExpired     = errors.New("trust update has expired (notAfter)")
	ErrUpdateUnsigned    = errors.New("trust update is not signed")
	ErrUpdateBadSig      = errors.New("trust update signature does not verify (tampered, or signed with another key)")
	ErrUpdateUntrusted   = errors.New("trust update is not signed by a trusted publisher key")
	ErrUpdateSelfSigned  = errors.New("trust update is signed only by a key it adds")
	ErrUpdateThreshold   = errors.New("trust update has fewer trusted signatures than the threshold")
	ErrUpdateEmptyResult = errors.New("trust update would leave no trusted publisher key")
)

// Update is a parsed, structurally valid trust update (not yet verified).
type Update struct {
	Serial, Prev        int64
	NotBefore, NotAfter time.Time
	Add                 []Key
	Remove              []string
	Threshold           int // 0: unchanged
	Note                string
	Signatures          []Signature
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

func bad(f string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrUpdateInvalid, fmt.Sprintf(f, a...))
}

// ParseUpdate reads a trust update strictly (duplicate keys and trailing data are refused) and validates its structure.
func ParseUpdate(b []byte) (*Update, error) {
	if len(b) > MaxUpdateBytes {
		return nil, bad("larger than %d bytes", MaxUpdateBytes)
	}
	doc, err := ParseObject(b)
	if err != nil {
		return nil, bad("%v", err)
	}
	return UpdateFromDoc(doc)
}

// UpdateFromDoc validates a decoded document.
func UpdateFromDoc(doc map[string]any) (*Update, error) {
	for k := range doc {
		if !topKeys[k] {
			return nil, bad("unknown field %q", k)
		}
	}
	if doc["type"] != UpdateType {
		return nil, bad(`type must be "trustUpdate"`)
	}
	if v, ok := intField(doc, "schema"); !ok || v != UpdateSchema {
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
			u.Signatures = append(u.Signatures, Signature{KeyID: kid, Sig: sig})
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
	pub, err := ParsePublic(pk)
	if err != nil || pk != base64.StdEncoding.EncodeToString(pub) {
		return Key{}, errors.New("publicKey: want standard base64 of a 32-byte Ed25519 key")
	}
	if id := KeyID(pub); kid != id {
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

// UpdateSignedBytes is the canonical JSON every update signature covers: the document without "signatures".
func UpdateSignedBytes(doc map[string]any) ([]byte, error) {
	rest := make(map[string]any, len(doc))
	for k, v := range doc {
		if k != SigField {
			rest[k] = v
		}
	}
	return Canonical(rest)
}

// Signers returns the keyIds in trusted whose signatures verify. A signature by a trusted key that does not verify
// is an error (the document was changed); signatures by other keys are ignored.
func (u *Update) Signers(trusted map[string]ed25519.PublicKey) ([]string, error) {
	if len(u.Signatures) == 0 {
		return nil, ErrUpdateUnsigned
	}
	c, err := UpdateSignedBytes(u.Doc)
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
			return nil, fmt.Errorf("%w (key %s)", ErrUpdateBadSig, s.KeyID)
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
		if pub, err := ParsePublic(k.PublicKey); err == nil {
			m[KeyID(pub)] = pub
		}
	}
	return m
}

// ApplyUpdate checks u against st at time now and returns the new state. st is not modified.
func ApplyUpdate(st State, u *Update, now time.Time) (State, Change, error) {
	ch := Change{Serial: u.Serial}
	if u.Serial <= st.Serial {
		return st, ch, fmt.Errorf("%w: serial %d, applied %d", ErrUpdateStale, u.Serial, st.Serial)
	}
	if st.Serial > 0 && u.Prev != st.Serial {
		return st, ch, fmt.Errorf("%w: prev %d, applied %d", ErrUpdateGap, u.Prev, st.Serial)
	}
	if now.Add(ClockSkew).Before(u.NotBefore) {
		return st, ch, fmt.Errorf("%w: %s", ErrUpdateNotYet, u.NotBefore.Format(TimeLayout))
	}
	if !now.Before(u.NotAfter) {
		return st, ch, fmt.Errorf("%w: %s", ErrUpdateExpired, u.NotAfter.Format(TimeLayout))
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
						return st, ch, ErrUpdateSelfSigned
					}
				}
			}
			return st, ch, fmt.Errorf("%w: signed by %s, trusted %s", ErrUpdateUntrusted, strings.Join(u.SignerIDs(), ", "), strings.Join(ids(st.Keys), ", "))
		}
		return st, ch, fmt.Errorf("%w: %d of %d", ErrUpdateThreshold, len(signers), need)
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
		return st, ch, ErrUpdateEmptyResult
	}
	if len(next.Keys) > MaxKeys {
		return st, ch, bad("more than %d trusted keys", MaxKeys)
	}
	if u.Threshold > 0 {
		next.Threshold = u.Threshold
	}
	if next.Threshold > len(next.Keys) {
		return st, ch, fmt.Errorf("%w: threshold %d with %d keys", ErrUpdateThreshold, next.Threshold, len(next.Keys))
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
		next, ch, err := ApplyUpdate(st, u, now)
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

// Signature is one signature of a trust update.
type Signature struct {
	KeyID string `json:"keyId"`
	Sig   string `json:"sig"`
}
