// SPDX-License-Identifier: Apache-2.0

package server

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/skip2/go-qrcode"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

// qrPayload is the pairing QR content (docs/PAIRING.md):
// {"v":1,"hub":"<public base URL>","code":"<code>","publishers":["<keyId>",…],"hubCertSha256":"<optional>"}.
// publishers are the keyIds the hub trusts, so a node can check the publisher keys the hub later hands it
// against this out-of-band list; hubCertSha256 lets it pin a self-signed hub certificate.
func qrPayload(hub, code string, publishers []string, certSha256 string) string {
	if publishers == nil {
		publishers = []string{}
	}
	b, _ := json.Marshal(struct {
		V          int      `json:"v"`
		Hub        string   `json:"hub"`
		Code       string   `json:"code"`
		Publishers []string `json:"publishers"`
		CertSha256 string   `json:"hubCertSha256,omitempty"`
	}{1, hub, code, publishers, certSha256})
	return string(b)
}

// hubCertSHA256 is pairing.hubCertSha256, else the SHA-256 of the leaf certificate in tls.cert (DER, hex), else "".
func (s *Server) hubCertSHA256() string {
	s.certOnce.Do(func() {
		s.certSum = strings.ToLower(strings.ReplaceAll(s.cfg.Pairing.HubCertSha256, ":", ""))
		if s.certSum != "" || s.cfg.TLS.Cert == "" {
			return
		}
		s.certSum = certFileSHA256(s.cfg.TLS.Cert)
	})
	return s.certSum
}

// certFileSHA256 is the SHA-256 (hex) of the first certificate in a PEM file (the leaf), or "".
func certFileSHA256(path string) string {
	pemBytes, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	if blk, _ := pem.Decode(pemBytes); blk != nil && blk.Type == "CERTIFICATE" {
		sum := sha256.Sum256(blk.Bytes)
		return hex.EncodeToString(sum[:])
	}
	return ""
}

// publishersJSON lists the trusted publisher keys for nodes: [{keyId, publicKey}].
func (s *Server) publishersJSON() []map[string]string {
	pk := s.keys.PublicKeys() // one snapshot: the trusted set may change meanwhile (revoked.go)
	ids := make([]string, 0, len(pk))
	for id := range pk {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]map[string]string, 0, len(pk))
	for _, id := range ids {
		out = append(out, map[string]string{"keyId": id, "publicKey": pk[id]})
	}
	return out
}

// qrSVG renders payload as an inline SVG (no JavaScript, no external assets; allowed by the dashboard's CSP).
func qrSVG(payload string) (template.HTML, error) {
	q, err := qrcode.New(payload, qrcode.Medium)
	if err != nil {
		return "", err
	}
	bm := q.Bitmap() // includes the quiet zone
	n := len(bm)
	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" class="qr" viewBox="0 0 %d %d" width="264" height="264" shape-rendering="crispEdges" role="img" aria-label="pairing QR code">`, n, n)
	fmt.Fprintf(&b, `<rect width="%d" height="%d" fill="#fff"/><path fill="#000" d="`, n, n)
	for y, row := range bm {
		for x, dark := range row {
			if dark {
				fmt.Fprintf(&b, "M%d %dh1v1h-1z", x, y)
			}
		}
	}
	b.WriteString(`"/></svg>`)
	return template.HTML(b.String()), nil //nolint:gosec // generated here from a fixed alphabet, no user markup
}

// hubBase is the public base URL nodes should use: publicBase, else derived from the request.
func (s *Server) hubBase(r *http.Request) string {
	if s.cfg.PublicBase != "" {
		return s.cfg.PublicBase
	}
	scheme := "http"
	if info(r).https {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func wsURL(base string) string {
	return strings.Replace(strings.Replace(base, "https://", "wss://", 1), "http://", "ws://", 1) + "/v1/nodes/connect"
}

type pairingCreated struct {
	ID        int64     `json:"id"`
	Code      string    `json:"code"`
	Name      string    `json:"name,omitempty"`
	ExpiresAt time.Time `json:"expiresAt"`
	QR        string    `json:"qr"`
	Hub       string    `json:"hub"`
	// LAN: the QR names the hub's LAN listener (pinned by its certificate) because the hub has no public address.
	LAN bool `json:"lan,omitempty"`
	// Warning: why a phone will probably not pair with this QR (an http:// or loopback address), for the page.
	Warning string `json:"warning,omitempty"`
}

// pairingHub is the address and certificate pin a pairing code's QR names. With publicBase, or when this page came
// over https, that is the hub's own address (as before). A default home hub has neither: the page is plain http on
// whatever Host the browser used, which the app refuses (it pairs over https only). Its LAN listener is https with a
// pinned self-signed certificate, so the QR names that instead: the endpoint on the address the browser used when
// it is one of them, else the first. lan is true when it did.
func (s *Server) pairingHub(r *http.Request) (base, pin string, lan bool) {
	base = s.hubBase(r)
	if s.cfg.PublicBase != "" || strings.HasPrefix(base, "https://") {
		return base, s.hubCertSHA256(), false
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	var first, same string
	var firstPin, samePin string
	for _, ep := range s.nodes.LAN() {
		u, err := url.Parse(ep.URL)
		if err != nil || u.Scheme != "wss" || u.Host == "" || ep.CertSha256 == "" {
			continue
		}
		if first == "" {
			first, firstPin = "https://"+u.Host, ep.CertSha256
		}
		if same == "" && strings.EqualFold(u.Hostname(), host) {
			same, samePin = "https://"+u.Host, ep.CertSha256
		}
	}
	switch {
	case same != "":
		return same, samePin, true
	case first != "":
		return first, firstPin, true
	}
	return base, s.hubCertSHA256(), false
}

// pairingWarning says why a phone will probably not pair with a QR naming base, or "".
func pairingWarning(base string) string {
	u, err := url.Parse(base)
	if err != nil {
		return ""
	}
	if ip, err := netip.ParseAddr(u.Hostname()); (err == nil && ip.IsLoopback()) || strings.EqualFold(u.Hostname(), "localhost") {
		return "This QR names " + u.Host + ", which only this machine can reach, so a phone cannot pair with it. Open this page by " +
			"the hub's network address, set the hub's public address (PUBLIC_BASE), or pair from the app with \"Find the hub on this network\"."
	}
	if u.Scheme != "https" {
		return "This QR names an http:// address, and the app pairs only over https. Set the hub's public https address " +
			"(PUBLIC_BASE) or a TLS certificate, or pair from the app with \"Find the hub on this network\"."
	}
	return ""
}

var nodeNameRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// createPairing makes a one-time code for name (may be empty) valid for ttlMin minutes (default 15).
func (s *Server) createPairing(r *http.Request, name string, ttlMin int) (pairingCreated, error) {
	name = strings.TrimSpace(name)
	if name != "" && !nodeNameRe.MatchString(name) {
		return pairingCreated{}, errors.New("name: 1-64 characters from A-Z a-z 0-9 . _ -")
	}
	if ttlMin == 0 {
		ttlMin = 15
	}
	if ttlMin < 1 || ttlMin > s.cfg.Pairing.MaxTTLMin {
		return pairingCreated{}, fmt.Errorf("ttlMin: 1..%d", s.cfg.Pairing.MaxTTLMin)
	}
	p, code, err := s.st.CreatePairing(s.cfg.KeyPepper, name, time.Duration(ttlMin)*time.Minute)
	if err != nil {
		return pairingCreated{}, err
	}
	base, pin, lan := s.pairingHub(r)
	slog.Info("pairing code created", "id", p.ID, "name", name, "expires", p.ExpiresAt, "hub", base, "lan", lan)
	return pairingCreated{ID: p.ID, Code: code, Name: name, ExpiresAt: p.ExpiresAt, QR: qrPayload(base, code, s.keys.IDs(), pin), Hub: base,
		LAN: lan, Warning: pairingWarning(base)}, nil
}

// Account pairing codes (docs/ACCOUNTS.md): short-lived and few per account.
const (
	accountPairingTTL     = 15 * time.Minute
	accountPairingMaxLive = 3
)

// createOwnerPairing makes a one-time code owned by owner: the node that redeems it becomes the account's. The QR
// names the public base URL (the address accounts use, also on a hosted cell) and carries no certificate pin: the
// public address has a publicly trusted certificate (passkeys require one), and the hub's own tls.cert may not be
// the one a node sees there (a TLS-terminating proxy in front of a hosted cell).
func (s *Server) createOwnerPairing(owner int64) (pairingCreated, error) {
	p, code, err := s.st.CreateOwnerPairing(s.cfg.KeyPepper, "", accountPairingTTL, owner, accountPairingMaxLive)
	if err != nil {
		return pairingCreated{}, err
	}
	base := s.cfg.PublicBase
	slog.Info("account pairing code created", "id", p.ID, "owner", owner, "expires", p.ExpiresAt)
	return pairingCreated{ID: p.ID, Code: code, ExpiresAt: p.ExpiresAt, QR: qrPayload(base, code, s.keys.IDs(), ""), Hub: base}, nil
}

// adminPairings serves /v1/admin/pairings[/{id}].
func (s *Server) adminPairings(w http.ResponseWriter, r *http.Request, rest string) {
	switch {
	case rest == "" && r.Method == http.MethodGet:
		ps, err := s.st.Pairings()
		if err != nil {
			apierr.Write(w, apierr.Internal, "listing pairings failed")
			return
		}
		if ps == nil {
			ps = []store.Pairing{}
		}
		writeJSON(w, 200, map[string]any{"pairings": ps})
	case rest == "" && r.Method == http.MethodPost:
		body, ok := readBody(w, r, 8<<10, apierr.Write)
		if !ok {
			return
		}
		var req struct {
			Name   string `json:"name"`
			TTLMin int    `json:"ttlMin"`
		}
		if len(body) > 0 {
			if err := json.Unmarshal(body, &req); err != nil {
				apierr.Write(w, apierr.BadRequest, "body: {\"name\"?, \"ttlMin\"?}")
				return
			}
		}
		pc, err := s.createPairing(r, req.Name, req.TTLMin)
		if errors.Is(err, store.ErrTooManyCodes) {
			apierr.Write(w, apierr.RateLimited, err.Error())
			return
		}
		if err != nil {
			apierr.Write(w, apierr.BadRequest, err.Error())
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, 201, pc)
	case rest == "":
		notAllowed(w, "GET, POST", false)
	default:
		id, err := strconv.ParseInt(strings.Trim(rest, "/"), 10, 64)
		if err != nil {
			apierr.Write(w, apierr.NotFound, "unknown endpoint "+trunc(r.URL.Path, 80))
			return
		}
		if r.Method == http.MethodGet {
			s.pairingStatus(w, id)
			return
		}
		if r.Method != http.MethodDelete {
			notAllowed(w, "GET, DELETE", false)
			return
		}
		if err := s.st.CancelPairing(id); err != nil {
			apierr.Write(w, apierr.NotFound, "no live pairing code with id "+strconv.FormatInt(id, 10))
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true})
	}
}

// pairingStatus serves GET /v1/admin/pairings/{id}: whether the code was redeemed, by which key, and the device
// fingerprint the redeeming node sent, so a tool can approve exactly that key (kinherd device add).
func (s *Server) pairingStatus(w http.ResponseWriter, id int64) {
	p, err := s.st.PairingByID(id)
	if err != nil {
		apierr.Write(w, apierr.NotFound, "no pairing with id "+strconv.FormatInt(id, 10))
		return
	}
	status := "live"
	switch {
	case p.UsedAt != nil && p.KeyID == 0:
		// Claimed, but the key (with its approval row) is not written yet, or the redeem failed: there is no key
		// to approve yet, and calling it redeemed would let a tool act on an empty fingerprint.
		status = "redeeming"
	case p.UsedAt != nil:
		status = "redeemed"
	case !p.ExpiresAt.After(time.Now()):
		status = "expired"
	}
	out := map[string]any{"id": p.ID, "name": p.Name, "status": status, "createdAt": p.CreatedAt, "expiresAt": p.ExpiresAt}
	if p.UsedAt != nil {
		var fp protocol.Device
		_ = json.Unmarshal([]byte(p.Device), &fp)
		out["redeemedAt"], out["redeemedKeyId"], out["nodeName"], out["deviceFingerprint"] = p.UsedAt, p.KeyID, p.NodeName, fp
		if p.KeyID != 0 {
			st, err := s.st.ApprovalStatus(p.KeyID)
			if err != nil {
				apierr.Write(w, apierr.Unavailable, "approval state unavailable")
				return
			}
			out["approval"] = st
		}
	}
	writeJSON(w, 200, out)
}

type pairRequest struct {
	Code   string          `json:"code"`
	Name   string          `json:"name"`
	Device protocol.Device `json:"device"`
}

// nodePair serves POST /v1/nodes/pair (no key): a one-time code becomes a new node key.
func (s *Server) nodePair(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		notAllowed(w, "POST", false)
		return
	}
	ri := info(r)
	if ok, wait := s.pubLimit.allow("pair:"+ipBucket(ri.ip), s.cfg.Pairing.AttemptsPer10Min, 10*time.Minute); !ok {
		apierr.RetryAfter(w, wait)
		apierr.Write(w, apierr.RateLimited, "too many pairing attempts from this address; try again later")
		return
	}
	body, ok := readBody(w, r, 16<<10, apierr.Write)
	if !ok {
		return
	}
	var req pairRequest
	if err := json.Unmarshal(body, &req); err != nil {
		apierr.Write(w, apierr.BadRequest, `body: {"code","name","device":{…}}`)
		return
	}
	p, err := s.st.ClaimPairing(s.cfg.KeyPepper, req.Code)
	if errors.Is(err, store.ErrPairingInvalid) || errors.Is(err, sql.ErrNoRows) {
		slog.Warn("pairing refused", "ip", s.storedIP(ri.ip))
		apierr.Write(w, apierr.Forbidden, store.ErrPairingInvalid.Error())
		return
	}
	if err != nil {
		apierr.Write(w, apierr.Internal, "pairing failed")
		return
	}
	paired := false
	defer func() {
		if !paired { // refused after the claim: the code is not used up (the device may try again once a slot is free)
			_ = s.st.UnclaimPairing(p.ID)
		}
	}()
	name := p.Name
	if name == "" {
		name = sanitizeNodeName(req.Name)
	}
	// An account's code (docs/ACCOUNTS.md) pairs a node of that account, under its namespace, exactly as an
	// account-approved device request does (nodePairDeviceToken): the account created this one-time code itself, so
	// that is the node's approval; the operator's codes keep requireNodeApproval.
	maxNodes := 0
	if p.Owner > 0 {
		u, err := s.st.UserByOwner(p.Owner)
		if err != nil || u.Status != store.UserActive {
			apierr.Write(w, apierr.Forbidden, "the account that created this code is disabled")
			return
		}
		l, _ := s.st.AccountLimits(p.Owner)
		maxNodes = l.MaxNodes // checked again in the transaction that creates the key
		if n, err := s.st.OwnerNodeSlots(p.Owner); err != nil || n >= maxNodes {
			apierr.Write(w, apierr.DeviceLimit, store.ErrNodeLimit.Error())
			return
		}
		name = keyPrefix(u) + name
		if len(name) > 60 {
			name = name[:60]
		}
	}
	if p.Owner == 0 && s.st.HandleOf(name) != "" { // the operator's device must not sit in an account's namespace (as nodePairDeviceToken)
		name = strings.ReplaceAll(name, ".", "-")
	}
	name = s.freeKeyName(name)
	k, secret, pending, err := s.createPairedKey(store.PairedKey{Name: name, Source: "code", Device: deviceJSON(req.Device), IP: s.storedIP(ri.ip),
		PairingID: p.ID, Owner: p.Owner, MaxNodes: maxNodes}, p.Owner > 0)
	if errors.Is(err, store.ErrNodeLimit) {
		apierr.Write(w, apierr.DeviceLimit, err.Error())
		return
	}
	if errors.Is(err, store.ErrAccountDisabled) { // disabled since it was read above
		apierr.Write(w, apierr.Forbidden, "the account that created this code is disabled")
		return
	}
	if err != nil {
		apierr.Write(w, apierr.Unavailable, "pairing failed; try again")
		return
	}
	paired = true
	ri.principal = nil
	ri.node = name
	slog.Info("node paired", "node", name, "keyId", k.ID, "pairing", p.ID, "ip", s.storedIP(ri.ip), "manufacturer", trunc(req.Device.Manufacturer, 64),
		"model", trunc(req.Device.Model, 64))
	base := s.hubBase(r)
	ups, _ := s.trustUpdatesJSON()
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 201, map[string]any{"nodeToken": secret, "name": name, "hubName": s.cfg.Name, "wsUrl": wsURL(base), "hub": base, "pending": pending,
		"publishers":   s.publishersJSON(),
		"trustUpdates": ups,
		"note":         "store the nodeToken now: the hub keeps only its hash"})
}

// nodeUnpairPath is where a node withdraws its own pairing (docs/PAIRING.md, "Unpairing").
const nodeUnpairPath = "/v1/nodes/unpair"

// nodeUnpair serves POST /v1/nodes/unpair with a node key: the hub revokes that key, as Remove on the dashboard or
// the account's Devices page would, so a device reset on the device itself does not leave a stale device behind
// (on an account it frees the device slot). A key can only remove itself; any other kind is refused.
func (s *Server) nodeUnpair(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	if r.Method != http.MethodPost {
		notAllowed(w, "POST", false)
		return
	}
	if p == nil || p.Kind != store.KindNode {
		apierr.Write(w, apierr.Forbidden, "only a node key may unpair, and only itself")
		return
	}
	if err := s.revoke(p.KeyID); err != nil {
		apierr.Write(w, apierr.Unavailable, "could not remove this device; try again")
		return
	}
	info(r).node = p.Name
	slog.Info("node unpaired itself", "node", p.Name, "keyId", p.KeyID, "ip", s.storedIP(info(r).ip))
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, map[string]any{"ok": true, "name": p.Name})
}

var nameJunk = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func sanitizeNodeName(s string) string {
	s = strings.Trim(nameJunk.ReplaceAllString(strings.TrimSpace(s), "-"), "-.")
	if len(s) > 48 {
		s = s[:48]
	}
	if s == "" {
		s = "node"
	}
	return s
}

// freeKeyName returns name, or name-2, name-3, … when an active key already uses it.
func (s *Server) freeKeyName(name string) string {
	if s.st.KeyNameFree(name) {
		return name
	}
	for i := 2; i < 1000; i++ {
		c := fmt.Sprintf("%s-%d", name[:min(len(name), 58)], i)
		if s.st.KeyNameFree(c) {
			return c
		}
	}
	return name + "-" + randomToken()[:6]
}
