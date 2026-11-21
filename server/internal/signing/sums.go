// SPDX-License-Identifier: Apache-2.0

package signing

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Detached signatures over a release's SHA256SUMS (docs/UPDATES.md, "Signed SHA256SUMS").
//
// SHA256SUMS.sig is plain text so that a POSIX shell with OpenSSL 3 can check it:
//
//	aigw-sha256sums-v1
//	release node-v0.2.0
//	sig 9f5f41fe560113f7 <base64 Ed25519 signature>
//	sig <another keyId> <…>                         (dual signing during a key rotation)
//
// Each signature is Ed25519, by the key with that keyId (the same keyIds as every other signed document), over
// the two header lines (each ending in "\n") followed by the SHA256SUMS bytes exactly as served. The header binds
// the signature to its purpose (it can never verify as a signed JSON document, whose payload starts with "{") and to
// the release, so an old release's SHA256SUMS cannot be passed off as another's.
const (
	SumsHeader  = "aigw-sha256sums-v1"
	MaxSumsSigs = 8
)

var (
	sumsReleaseRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,63}$`)
	sumsKidRe     = regexp.MustCompile(`^[0-9a-f]{16}$`)
	sumsSigRe     = regexp.MustCompile(`^[A-Za-z0-9+/]{86}==$`)
)

// SumsSignature is a parsed SHA256SUMS.sig.
type SumsSignature struct {
	Release string
	Sigs    []Signature
}

// SumsMessage is what each signature of SHA256SUMS.sig covers.
func SumsMessage(release string, sums []byte) []byte {
	var b bytes.Buffer
	b.WriteString(SumsHeader + "\nrelease " + release + "\n")
	b.Write(sums)
	return b.Bytes()
}

// SignSums signs release's SHA256SUMS with priv.
func SignSums(release string, sums []byte, priv ed25519.PrivateKey) (Signature, error) {
	if !sumsReleaseRe.MatchString(release) {
		return Signature{}, fmt.Errorf("SHA256SUMS.sig: release name %q", release)
	}
	return Signature{KeyID: KeyID(priv.Public().(ed25519.PublicKey)),
		Sig: base64.StdEncoding.EncodeToString(ed25519.Sign(priv, SumsMessage(release, sums)))}, nil
}

// Add adds sig, replacing an earlier signature by the same key.
func (s *SumsSignature) Add(sig Signature) {
	for i, e := range s.Sigs {
		if e.KeyID == sig.KeyID {
			s.Sigs[i] = sig
			return
		}
	}
	s.Sigs = append(s.Sigs, sig)
}

// Marshal is the file's bytes.
func (s *SumsSignature) Marshal() []byte {
	var b strings.Builder
	b.WriteString(SumsHeader + "\nrelease " + s.Release + "\n")
	for _, e := range s.Sigs {
		b.WriteString("sig " + e.KeyID + " " + e.Sig + "\n")
	}
	return []byte(b.String())
}

// ParseSumsSig reads SHA256SUMS.sig strictly (exact header, 1 to MaxSumsSigs signatures, one per keyId).
func ParseSumsSig(b []byte) (*SumsSignature, error) {
	if len(b) > 4096 {
		return nil, errors.New("SHA256SUMS.sig: too large")
	}
	if len(b) == 0 || b[len(b)-1] != '\n' {
		return nil, errors.New("SHA256SUMS.sig: must end with a newline")
	}
	lines := strings.Split(string(b[:len(b)-1]), "\n")
	if len(lines) < 3 || lines[0] != SumsHeader {
		return nil, fmt.Errorf("SHA256SUMS.sig: want %q, a release line and at least one signature", SumsHeader)
	}
	rel, ok := strings.CutPrefix(lines[1], "release ")
	if !ok || !sumsReleaseRe.MatchString(rel) {
		return nil, errors.New("SHA256SUMS.sig: second line must be \"release <name>\"")
	}
	s := &SumsSignature{Release: rel}
	seen := map[string]bool{}
	for _, l := range lines[2:] {
		f := strings.Split(l, " ")
		if len(f) != 3 || f[0] != "sig" || !sumsKidRe.MatchString(f[1]) || !sumsSigRe.MatchString(f[2]) {
			return nil, fmt.Errorf("SHA256SUMS.sig: line %q is not \"sig <keyId> <base64 signature>\"", l)
		}
		if seen[f[1]] {
			return nil, fmt.Errorf("SHA256SUMS.sig: keyId %s signs twice", f[1])
		}
		seen[f[1]] = true
		s.Sigs = append(s.Sigs, Signature{KeyID: f[1], Sig: f[2]})
	}
	if len(s.Sigs) > MaxSumsSigs {
		return nil, fmt.Errorf("SHA256SUMS.sig: at most %d signatures", MaxSumsSigs)
	}
	return s, nil
}

// VerifySums checks SHA256SUMS.sig for release's SHA256SUMS. Signatures by keys the keyring does not know are
// ignored (a newer or retired key during a rotation); at least one must be by a trusted key, and every signature by
// a trusted key must verify. It returns the trusted keyIds that signed.
func (k *Keyring) VerifySums(release string, sums, sigFile []byte) ([]string, error) {
	s, err := ParseSumsSig(sigFile)
	if err != nil {
		return nil, err
	}
	if s.Release != release {
		return nil, fmt.Errorf("SHA256SUMS.sig is for release %s, not %s", s.Release, release)
	}
	msg := SumsMessage(release, sums)
	var ok, unknown []string
	for _, e := range s.Sigs {
		var pub ed25519.PublicKey
		if k != nil {
			pub = k.keys[e.KeyID]
		}
		if pub == nil {
			unknown = append(unknown, e.KeyID)
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(e.Sig)
		if err != nil || len(raw) != ed25519.SignatureSize || !ed25519.Verify(pub, msg, raw) {
			return nil, fmt.Errorf("SHA256SUMS.sig: keyId %s: %w", e.KeyID, ErrBadSig)
		}
		ok = append(ok, e.KeyID)
	}
	if len(ok) == 0 {
		return nil, fmt.Errorf("SHA256SUMS.sig: %w: keyIds %s", ErrUnknownKey, strings.Join(unknown, ", "))
	}
	return ok, nil
}
