// SPDX-License-Identifier: Apache-2.0

package releases

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"kinherd.dev/hub/server/internal/signing"
)

// InstallerDefaults are what a hub fills into install.sh when it serves it (GET /install.sh).
type InstallerDefaults struct {
	Hub        string   // https://ai.example.org or https://192.168.1.10:8443
	CertSHA256 string   // pin of a self-signed hub certificate (the LAN listener's)
	Publishers []string // keyIds the hub trusts
	// PublisherKeys are the hub's trusted publisher keys, keyId → base64 public key: install.sh checks
	// SHA256SUMS.sig with them (they are no more trustworthy than the script itself: docs/UPDATES.md, trust chain).
	PublisherKeys map[string]string
	Release       string // the release the script belongs to
	ReleaseURL    string // where its files are: <hub>/downloads/<release>
}

var (
	urlValRe = regexp.MustCompile(`^https?://[A-Za-z0-9.\-\[\]:]+(/[A-Za-z0-9._~/+-]*)?$`)
	hexRe    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	kidRe    = regexp.MustCompile(`^[0-9a-f]{16}$`)
	pubRe    = regexp.MustCompile(`^[A-Za-z0-9+/]{43}=$`)
)

// installer placeholders: lines of install.sh replaced as a whole (the GitHub copy keeps them empty).
var placeholders = []string{"HUB_DEFAULT", "HUB_CERT_DEFAULT", "PUBLISHER_DEFAULT", "RELEASE_DEFAULT", "RELEASE_URL_DEFAULT"}

// optional placeholders: added later, so an installer without them is still templated (and verifies less).
var optionalPlaceholders = []string{"PUBLISHER_KEYS_DEFAULT"}

// TemplateInstaller fills the defaults into install.sh. Every value is validated against a strict pattern and
// single-quoted, so nothing a client sends (the Host header) can inject shell.
func TemplateInstaller(script []byte, d InstallerDefaults) ([]byte, error) {
	if d.Hub != "" && !urlValRe.MatchString(d.Hub) {
		return nil, fmt.Errorf("hub URL %q is not a plain http(s) URL", d.Hub)
	}
	if d.ReleaseURL != "" && !urlValRe.MatchString(d.ReleaseURL) {
		return nil, fmt.Errorf("release URL %q is not a plain http(s) URL", d.ReleaseURL)
	}
	if d.CertSHA256 != "" && !hexRe.MatchString(d.CertSHA256) {
		return nil, errors.New("certificate pin: 64 lowercase hex")
	}
	for _, k := range d.Publishers {
		if !kidRe.MatchString(k) {
			return nil, fmt.Errorf("publisher keyId %q", k)
		}
	}
	if d.Release != "" && !ReleaseRe.MatchString(d.Release) {
		return nil, fmt.Errorf("release %q", d.Release)
	}
	var keys []string
	for kid, pub := range d.PublisherKeys {
		k, err := signing.ParsePublic(pub)
		if !kidRe.MatchString(kid) || !pubRe.MatchString(pub) || err != nil || signing.KeyID(k) != kid {
			return nil, fmt.Errorf("publisher key %q=%q: want keyId=base64 of a 32-byte key with that keyId", kid, pub)
		}
		keys = append(keys, kid+"="+pub)
	}
	sort.Strings(keys)
	vals := map[string]string{"HUB_DEFAULT": d.Hub, "HUB_CERT_DEFAULT": d.CertSHA256, "PUBLISHER_DEFAULT": strings.Join(d.Publishers, " "),
		"RELEASE_DEFAULT": d.Release, "RELEASE_URL_DEFAULT": d.ReleaseURL, "PUBLISHER_KEYS_DEFAULT": strings.Join(keys, " ")}
	lines := bytes.Split(script, []byte("\n"))
	found := 0
	for i, l := range lines {
		for _, p := range placeholders {
			if string(l) == p+"=''" {
				lines[i] = []byte(p + "='" + vals[p] + "'")
				found++
			}
		}
		for _, p := range optionalPlaceholders {
			if string(l) == p+"=''" {
				lines[i] = []byte(p + "='" + vals[p] + "'")
			}
		}
	}
	switch {
	case found == len(placeholders):
		return bytes.Join(lines, []byte("\n")), nil
	case found != 0:
		return nil, fmt.Errorf("install.sh has %d of the %d default lines (%s='')", found, len(placeholders), strings.Join(placeholders, "='', "))
	case len(lines) == 0 || !bytes.HasPrefix(lines[0], []byte("#!")):
		return nil, errors.New("install.sh does not start with #!")
	}
	// an installer from before the placeholders: it reads the same defaults from the environment
	var env []string
	for _, kv := range [][2]string{{"AIGW_HUB", d.Hub}, {"AIGW_HUB_CERT_SHA256", d.CertSHA256}, {"AIGW_PUBLISHER", strings.Join(d.Publishers, ",")},
		{"AIGW_RELEASE_URL", d.ReleaseURL}} {
		if kv[1] != "" {
			env = append(env, fmt.Sprintf(": \"${%s:=%s}\"; export %s", kv[0], kv[1], kv[0]))
		}
	}
	head := append([]byte(nil), lines[0]...)
	rest := bytes.Join(lines[1:], []byte("\n"))
	out := append(head, []byte("\n# defaults from the hub that served this script\n"+strings.Join(env, "\n")+"\n")...)
	return append(out, rest...), nil
}
