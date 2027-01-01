// SPDX-License-Identifier: Apache-2.0

package nodes

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/clientip"
	"kinherd.dev/hub/server/internal/protocol"
)

// RegisterPath is the phone hub's node heartbeat endpoint.
const RegisterPath = "/v1/nodes/register"

// MaxRegisterBytes bounds a registration body (as on the phone hub).
const MaxRegisterBytes = 64 * 1024

// Registration is the body of POST /v1/nodes/register, exactly as the phone's NodeRegistrar sends it.
type Registration struct {
	Name          string           `json:"name"`
	URL           string           `json:"url"`
	CertSha256    string           `json:"certSha256"`
	CallbackToken string           `json:"callbackToken"`
	Models        []protocol.Model `json:"models"`
	Capacity      map[string]any   `json:"capacity"`
	Version       string           `json:"version"`
	Device        *protocol.Device `json:"device,omitempty"` // optional extra

	// KeyState, if set, looks the key up again once the node is attached, as WSConfig.KeyState does: a key disabled or
	// revoked since the request was authenticated took only the nodes attached then.
	KeyState func(keyID int64) KeyState `json:"-"`
}

// RegisterAnswer is the phone hub's answer.
type RegisterAnswer struct {
	OK              bool   `json:"ok"`
	Hub             string `json:"hub"`
	Node            string `json:"node"`
	TTLSeconds      int    `json:"ttlSeconds"`
	IntervalSeconds int    `json:"intervalSeconds"`
}

var hex64 = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Register adds or refreshes an HTTPS node. name comes from the node key, so a node can only (re)register itself;
// remoteIP (after trusted-proxy resolution) must be the host of the URL it reports.
func (m *Manager) Register(name string, keyID int64, remoteIP string, reg Registration) (RegisterAnswer, *RunError) {
	bad := func(msg string) (RegisterAnswer, *RunError) {
		return RegisterAnswer{}, &RunError{Code: apierr.BadRequest, Message: msg}
	}
	if m.isRevoked(keyID) {
		return RegisterAnswer{}, &RunError{Code: apierr.Forbidden, Message: "node key revoked"}
	}
	if name == m.cfg.HubName {
		return RegisterAnswer{}, &RunError{Code: apierr.Conflict, Message: fmt.Sprintf("node name %q is this hub's own name", name)}
	}
	u, err := url.Parse(strings.TrimSpace(reg.URL))
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Hostname() == "" || u.Port() == "" {
		return bad("url: must be https://<host>:<port>")
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.User != nil {
		return bad("url: must not have a path or query")
	}
	if p, err := strconv.Atoi(u.Port()); err != nil || p < 1 || p > 65535 {
		return bad("url: bad port")
	}
	tok := reg.CallbackToken
	if len(tok) < 32 || len(tok) > 256 {
		return bad("callbackToken: at least 32 characters")
	}
	for _, c := range tok {
		if c <= 0x20 || c >= 0x7f {
			return bad("callbackToken: whitespace or control characters")
		}
	}
	fp := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(reg.CertSha256), ":", ""))
	if !hex64.MatchString(fp) {
		return bad("certSha256: 64 hex digits (colons allowed)")
	}
	host := u.Hostname()
	ha, err1 := netip.ParseAddr(host)
	ra, err2 := netip.ParseAddr(remoteIP)
	if err1 != nil || err2 != nil || ha.Unmap() != ra.Unmap() {
		return bad("url: host must be the address the node registers from (" + remoteIP + ")")
	}
	if reg.Models == nil {
		return bad("models: list required")
	}
	if len(reg.Models) > 64 {
		return bad("models: at most 64")
	}
	models, err := m.sanitizeModels(reg.Models)
	if err != nil {
		return bad(err.Error())
	}
	capacity := map[string]float64{}
	for k, v := range reg.Capacity {
		if f, ok := v.(float64); ok && len(k) <= 32 && len(capacity) < 16 {
			capacity[k] = f
		}
	}
	label := reg.Name
	if label == "" {
		label = name
	}
	version := reg.Version
	if version == "" {
		version = "?"
	}
	base := "https://" + net.JoinHostPort(host, u.Port())

	m.mu.Lock()
	if keyID != 0 && m.revoked[keyID] {
		m.mu.Unlock()
		return RegisterAnswer{}, &RunError{Code: apierr.Forbidden, Message: "node key revoked"}
	}
	m.pruneLocked()
	old := m.nodes[name]
	if old != nil && old.Source != SourceRegistered {
		m.mu.Unlock()
		return RegisterAnswer{}, &RunError{Code: apierr.Conflict, Message: fmt.Sprintf("node %q is connected over WebSocket", name)}
	}
	if old != nil && old.URL == base && old.CertSha256 == fp && old.t.(*httpsTransport).token == tok {
		// plain heartbeat: refresh in place, keep latency and counters
		old.models, old.lastSeen, old.down, old.Capacity, old.Label, old.AppVersion = models, m.now(), false, capacity, trunc(label, 64), trunc(version, 64)
		if reg.Device != nil {
			old.Device = sanitizeDevice(*reg.Device)
		}
		m.signal()
		m.mu.Unlock()
		return m.registerAnswer(name), nil
	}
	m.mu.Unlock()
	n := &Node{Name: name, KeyID: keyID, Source: SourceRegistered, Label: trunc(label, 64), AppVersion: trunc(version, 64), RemoteIP: remoteIP,
		URL: base, CertSha256: fp, Capacity: capacity, LANLink: privateURL(base), t: newHTTPSTransport(base, fp, tok)}
	if reg.Device != nil {
		n.Device = sanitizeDevice(*reg.Device)
	}
	_, also, err := m.attach(n, models)
	for _, o := range also {
		o.t.close(protocol.CloseReplaced, "replaced by a new connection with the same node key")
	}
	if errors.Is(err, ErrRevoked) {
		return RegisterAnswer{}, &RunError{Code: apierr.Forbidden, Message: "node key revoked"}
	} else if err != nil {
		return RegisterAnswer{}, &RunError{Code: apierr.Conflict, Message: err.Error()}
	}
	if keyID != 0 && reg.KeyState != nil {
		if st := reg.KeyState(keyID); st != KeyActive {
			m.dropKey(keyID, st == KeyRevoked)
			return RegisterAnswer{}, &RunError{Code: apierr.Forbidden, Message: "node key disabled or revoked"}
		}
	}
	return m.registerAnswer(name), nil
}

func (m *Manager) registerAnswer(name string) RegisterAnswer {
	return RegisterAnswer{OK: true, Hub: m.cfg.HubName, Node: name, TTLSeconds: int(m.cfg.Offline / time.Second), IntervalSeconds: 30}
}

// httpsTransport calls a node's own API over HTTPS, trusting only the certificate whose DER SHA-256 is pinned
// (no CAs; the host name is not checked because nodes are addressed by IP with self-signed certificates).
type httpsTransport struct {
	base, pin, token string
	client           *http.Client
}

// MaxAnswer bounds a node's answer.
const MaxAnswer = 8 << 20

func newHTTPSTransport(base, pin, token string) *httpsTransport {
	tlsCfg := &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: true, //nolint:gosec // chain verification is replaced by the pin check below
	}
	tlsCfg.VerifyConnection = func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) == 0 {
			return errors.New("node sent no certificate")
		}
		sum := sha256.Sum256(cs.PeerCertificates[0].Raw)
		if hex.EncodeToString(sum[:]) != pin {
			return errors.New("node certificate does not match the pinned certSha256")
		}
		return nil
	}
	tr := &http.Transport{
		TLSClientConfig:       tlsCfg,
		DialContext:           (&net.Dialer{Timeout: 3 * time.Second}).DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       60 * time.Second,
		ResponseHeaderTimeout: 0,
		ForceAttemptHTTP2:     false,
	}
	return &httpsTransport{base: base, pin: pin, token: token, client: &http.Client{Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func (t *httpsTransport) run(ctx context.Context, model, contentType string, body []byte) (Answer, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.base+"/v1/models/"+model+"/run", bytes.NewReader(body))
	if err != nil {
		return Answer{}, fmt.Errorf("%w: %v", ErrTransport, err)
	}
	req.Header.Set("Authorization", "Bearer "+t.token)
	req.Header.Set("X-Gateway-Hop", "1")
	other := "0"
	if runOtherOwner(ctx) {
		other = "1"
	}
	req.Header.Set(HeaderOtherOwner, other) // docs/REVOCATION.md
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")
	resp, err := t.client.Do(req)
	if err != nil {
		var ne net.Error
		if errors.Is(ctx.Err(), context.Canceled) {
			return Answer{}, ErrCanceled
		}
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout() && ctx.Err() != nil) {
			return Answer{}, ErrTimeout
		}
		return Answer{}, fmt.Errorf("%w: %v", ErrTransport, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, MaxAnswer+1))
	if err != nil {
		if ctx.Err() != nil {
			return Answer{}, ctxErr(ctx)
		}
		return Answer{}, fmt.Errorf("%w: reading answer: %v", ErrTransport, err)
	}
	if len(b) > MaxAnswer {
		return Answer{Status: 502}, nil
	}
	ra, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
	if !json.Valid(b) || len(b) == 0 || b[0] != '{' {
		return Answer{Status: resp.StatusCode, Body: nil, RetryAfter: ra}, nil
	}
	return Answer{Status: resp.StatusCode, Body: b, RetryAfter: ra}, nil
}

func (t *httpsTransport) close(int, string) { t.client.CloseIdleConnections() }

// privateURL reports whether u's host is a private IP literal (the hub dials it over the LAN).
func privateURL(u string) bool {
	p, err := url.Parse(u)
	return err == nil && clientip.PrivateHost(p.Hostname())
}
