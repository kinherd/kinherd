// SPDX-License-Identifier: Apache-2.0

package trust

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// SHA256SUMS.sig, the detached signature of a release's SHA256SUMS (docs/UPDATES.md, "Signed SHA256SUMS"; the hub's
// server/internal/signing/sums.go writes it, testdata/sums-vector.json keeps the two in step):
//
//	aigw-sha256sums-v1
//	release node-v0.2.0
//	sig <keyId> <base64 Ed25519 over the two header lines + SHA256SUMS>
//	…
const SumsHeader = "aigw-sha256sums-v1"

var (
	sumsReleaseRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,63}$`)
	sumsKidRe     = regexp.MustCompile(`^[0-9a-f]{16}$`)
	sumsSigRe     = regexp.MustCompile(`^[A-Za-z0-9+/]{86}==$`)
)

// VerifySums checks sigFile (SHA256SUMS.sig) over sums for release. Signatures by unknown keys are ignored; at
// least one must be by a trusted key and every trusted one must verify. It returns the trusted keyIds that signed.
func (k *Keyring) VerifySums(release string, sums, sigFile []byte) ([]string, error) {
	if len(sigFile) > 4096 || len(sigFile) == 0 || sigFile[len(sigFile)-1] != '\n' {
		return nil, errors.New("SHA256SUMS.sig: malformed")
	}
	lines := strings.Split(string(sigFile[:len(sigFile)-1]), "\n")
	if len(lines) < 3 || len(lines) > 10 || lines[0] != SumsHeader {
		return nil, fmt.Errorf("SHA256SUMS.sig: want %q, a release line and 1 to 8 signatures", SumsHeader)
	}
	rel, ok := strings.CutPrefix(lines[1], "release ")
	if !ok || !sumsReleaseRe.MatchString(rel) {
		return nil, errors.New(`SHA256SUMS.sig: second line must be "release <name>"`)
	}
	if rel != release {
		return nil, fmt.Errorf("SHA256SUMS.sig is for release %s, not %s", rel, release)
	}
	var msg bytes.Buffer
	msg.WriteString(SumsHeader + "\nrelease " + rel + "\n")
	msg.Write(sums)
	seen := map[string]bool{}
	var good, unknown []string
	for _, l := range lines[2:] {
		f := strings.Split(l, " ")
		if len(f) != 3 || f[0] != "sig" || !sumsKidRe.MatchString(f[1]) || !sumsSigRe.MatchString(f[2]) || seen[f[1]] {
			return nil, fmt.Errorf("SHA256SUMS.sig: bad line %q", l)
		}
		seen[f[1]] = true
		pub := k.get(f[1])
		if pub == nil {
			unknown = append(unknown, f[1])
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(f[2])
		if err != nil || !ed25519.Verify(pub, msg.Bytes(), raw) {
			return nil, fmt.Errorf("SHA256SUMS.sig: keyId %s: %w", f[1], ErrBadSig)
		}
		good = append(good, f[1])
	}
	if len(good) == 0 {
		return nil, fmt.Errorf("SHA256SUMS.sig: %w: keyIds %s", ErrUnknownKey, strings.Join(unknown, ", "))
	}
	return good, nil
}
