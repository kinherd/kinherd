// SPDX-License-Identifier: Apache-2.0

package hub

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Pin is the hub a node is paired with (Android's pair/HubPin): once paired the node refuses to be re-pointed to
// another hub (or to drop or swap a pinned certificate) until the pairing is reset locally. Origins are
// "https://host[:port]" with ws/wss/http normalised to https, so a LAN address and the WebSocket URL compare by
// host and port.
type Pin struct {
	Pair       string `json:"pair"`                 // origin the pairing was redeemed at
	Link       string `json:"link"`                 // origin of the WebSocket the token is sent to
	CertSHA256 string `json:"certSha256,omitempty"` // leaf certificate pin, when the hub is self-signed
}

// Origin is "https://host[:port]" of an http(s)/ws(s) URL, default port 443 dropped; "" when not a URL.
func Origin(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" {
		return ""
	}
	port := u.Port()
	o := "https://" + strings.ToLower(u.Hostname())
	if port != "" && port != "443" {
		o += ":" + port
	}
	return o
}

// Allows reports whether hubURL is this pinned hub.
func (p *Pin) Allows(hubURL string) bool {
	o := Origin(hubURL)
	return o != "" && (o == p.Pair || o == p.Link)
}

// CheckRepoint refuses pairing with hubURL while pinned to another hub, or with another (or no) certificate when
// the pin holds one. p nil = not paired.
func (p *Pin) CheckRepoint(hubURL, certSHA256 string) error {
	if p == nil {
		return nil
	}
	if !p.Allows(hubURL) {
		return fmt.Errorf("this node is paired with %s; it will not switch to %s until the pairing is reset (kinherd-node reset)", p.Pair, Origin(hubURL))
	}
	if p.CertSHA256 != "" && !strings.EqualFold(p.CertSHA256, certSHA256) {
		return fmt.Errorf("this node pinned the hub's certificate %s…; a new pairing must carry the same certificate pin, or reset the pairing first", p.CertSHA256[:12])
	}
	return nil
}

// CheckAnswer checks the wsUrl a pairing answer sends the node to: it must have the origin of the pinned link
// when re-pairing, else of the hub the code was redeemed at, so an answer cannot redirect the token elsewhere.
// Origins ignore the scheme, so a code redeemed over https:// also needs a wss:// answer: else the node would send
// its token in clear text (the Android app accepts only wss:// too).
func CheckAnswer(p *Pin, hubURL, wsURL string) error {
	want := Origin(hubURL)
	if p != nil {
		want = p.Link
	}
	if got := Origin(wsURL); got == "" || got != want {
		return fmt.Errorf("the hub's answer points the node at %s, not at %s; refused", got, want)
	}
	u, err := url.Parse(wsURL)
	if err != nil || (u.Scheme != "ws" && u.Scheme != "wss") {
		return fmt.Errorf("wsUrl %q is not a ws:// or wss:// URL", wsURL)
	}
	if h, err := url.Parse(strings.TrimSpace(hubURL)); err == nil && h.Scheme == "https" && u.Scheme != "wss" {
		return fmt.Errorf("the hub's answer asks for a clear-text link (%s) after pairing over https://; refused: set the hub's PUBLIC_BASE to https:// (or list the proxy in its trusted proxies)", Origin(wsURL))
	}
	return nil
}

// CheckLink refuses a configured link that is not the pinned hub.
func (p *Pin) CheckLink(linkURL, certSHA256 string) error {
	if p == nil {
		return nil
	}
	if Origin(linkURL) != p.Link {
		return fmt.Errorf("hub link %s is not the paired hub %s (reset the pairing to change hubs)", Origin(linkURL), p.Link)
	}
	if p.CertSHA256 != "" && !strings.EqualFold(p.CertSHA256, certSHA256) {
		return errors.New("the hub certificate pin differs from the one pinned at pairing (reset the pairing to change it)")
	}
	return nil
}

// TLSConfig is the system trust store, or, with a pin, exactly that leaf certificate (SHA-256 of the DER; the
// host name is then not checked, as for a self-signed hub).
func TLSConfig(certSHA256 string) *tls.Config {
	if certSHA256 == "" {
		return &tls.Config{MinVersion: tls.VersionTLS12}
	}
	want := strings.ToLower(certSHA256)
	return &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: true, // replaced by the pin check below
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			if len(raw) == 0 {
				return errors.New("hub sent no certificate")
			}
			s := sha256.Sum256(raw[0])
			if hex.EncodeToString(s[:]) != want {
				return fmt.Errorf("hub certificate %s… is not the pinned %s…", hex.EncodeToString(s[:6]), want[:12])
			}
			return nil
		},
	}
}

// HTTPClient is a client for pairing and package downloads: pinned TLS, no redirects (a redirect could carry the
// token to another host), sane timeouts.
func HTTPClient(certSHA256 string, timeout time.Duration) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = TLSConfig(certSHA256)
	return &http.Client{Transport: tr, Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// CheckDiscoveredAnswer checks the wsUrl of a pairing redeemed at a discovered hub's LAN listener (pairURL, over
// TLS pinned to the certificate the user confirmed): the hub may name its LAN endpoint itself, or another origin
// (its public URL) as wss:// only, which the node then verifies against the system trust store. Never ws://
// elsewhere: the token would leave in clear.
func CheckDiscoveredAnswer(pairURL, wsURL string) error {
	u, err := url.Parse(wsURL)
	if err != nil || Origin(wsURL) == "" {
		return fmt.Errorf("wsUrl %q is not a URL", wsURL)
	}
	if u.Scheme != "wss" {
		return fmt.Errorf("the hub's answer asks for a clear-text link (%s); refused: a discovered hub must use wss://", Origin(wsURL))
	}
	_ = pairURL // any wss origin: the answer is authenticated by the pinned pairing connection
	return nil
}
