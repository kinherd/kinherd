// SPDX-License-Identifier: Apache-2.0

package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"kinherd.dev/hub/node-linux/internal/probe"
	"kinherd.dev/hub/node-linux/internal/trust"
)

// PairResult is the hub's answer to a redeemed code or an approved device request.
type PairResult struct {
	NodeToken  string      `json:"nodeToken"`
	Name       string      `json:"name"`
	HubName    string      `json:"hubName"`
	WSURL      string      `json:"wsUrl"`
	Hub        string      `json:"hub"`
	Pending    bool        `json:"pending"`
	Publishers []trust.Key `json:"publishers"`
	// TrustUpdates is the hub's signed trust-update chain; the node applies it over the keys it pinned.
	TrustUpdates []json.RawMessage `json:"trustUpdates,omitempty"`
}

// DeviceAuth is the start of a device authorization (RFC 8628 style).
type DeviceAuth struct {
	DeviceCode              string   `json:"deviceCode"`
	UserCode                string   `json:"userCode"`
	VerificationURL         string   `json:"verificationUrl"`
	VerificationURLComplete string   `json:"verificationUrlComplete"`
	ExpiresIn               int      `json:"expiresIn"`
	Interval                int      `json:"interval"`
	Publishers              []string `json:"publishers"` // keyIds the hub trusts (not out of band: informational)
}

// FormatUserCode is "K7TQ-3MZA".
func FormatUserCode(c string) string {
	if len(c) == 8 {
		return c[:4] + "-" + c[4:]
	}
	return c
}

// APIError is an error answer of the hub.
type APIError struct {
	Status     int
	Code, Msg  string
	RetryAfter int
}

func (e *APIError) Error() string {
	return fmt.Sprintf("hub answered %d %s: %s", e.Status, e.Code, e.Msg)
}

// Pairer talks to the pairing endpoints.
type Pairer struct {
	HTTP *http.Client
	Hub  string // base URL
	// Sleep waits between polls (tests replace it).
	Sleep func(context.Context, time.Duration) error
}

func (p *Pairer) post(ctx context.Context, path string, body any, out any) error {
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(p.Hub, "/")+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		e := &APIError{Status: resp.StatusCode}
		var eb struct {
			Error struct{ Code, Message string } `json:"error"`
		}
		if json.Unmarshal(data, &eb) == nil {
			e.Code, e.Msg = eb.Error.Code, eb.Error.Message
		}
		if e.Code == "" {
			e.Msg = strings.TrimSpace(string(data))
			if len(e.Msg) > 200 {
				e.Msg = e.Msg[:200]
			}
		}
		e.RetryAfter, _ = strconv.Atoi(resp.Header.Get("Retry-After"))
		return e
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("hub answer is not JSON: %w", err)
	}
	return nil
}

// PairCode redeems a pairing code (POST /v1/nodes/pair).
func (p *Pairer) PairCode(ctx context.Context, code, name string, dev probe.Facts) (*PairResult, error) {
	var r PairResult
	if err := p.post(ctx, "/v1/nodes/pair", map[string]any{"code": code, "name": name, "device": dev}, &r); err != nil {
		return nil, err
	}
	return &r, validate(&r)
}

// StartDevice starts a device authorization (POST /v1/nodes/pair/device).
func (p *Pairer) StartDevice(ctx context.Context, name string, dev probe.Facts) (*DeviceAuth, error) {
	var a DeviceAuth
	if err := p.post(ctx, "/v1/nodes/pair/device", map[string]any{"name": name, "device": dev}, &a); err != nil {
		return nil, err
	}
	if len(a.DeviceCode) != 64 || a.UserCode == "" {
		return nil, errors.New("hub answer lacks deviceCode/userCode")
	}
	if a.Interval <= 0 {
		a.Interval = 5
	}
	if a.ExpiresIn <= 0 {
		a.ExpiresIn = 900
	}
	return &a, nil
}

// ErrDenied and ErrExpired end a device authorization.
var (
	ErrDenied  = errors.New("an admin denied this device on the hub")
	ErrExpired = errors.New("the authorization request expired (or was already used); start again")
)

// PollDevice polls POST /v1/nodes/pair/device/token until approved, denied or expired, no faster than the
// interval (which grows on slow_down). polling is called before each wait with the current interval.
func (p *Pairer) PollDevice(ctx context.Context, a *DeviceAuth, polling func(intervalSec int)) (*PairResult, error) {
	sleep := p.Sleep
	if sleep == nil {
		sleep = func(ctx context.Context, d time.Duration) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(d):
				return nil
			}
		}
	}
	interval := a.Interval
	deadline := time.Now().Add(time.Duration(a.ExpiresIn) * time.Second)
	for {
		if polling != nil {
			polling(interval)
		}
		if err := sleep(ctx, time.Duration(interval)*time.Second); err != nil {
			return nil, err
		}
		var r PairResult
		err := p.post(ctx, "/v1/nodes/pair/device/token", map[string]string{"deviceCode": a.DeviceCode}, &r)
		if err == nil {
			return &r, validate(&r)
		}
		var ae *APIError
		if !errors.As(err, &ae) {
			if time.Now().After(deadline) {
				return nil, ErrExpired
			}
			continue // network hiccup: keep polling until the request expires
		}
		switch ae.Code {
		case "authorization_pending":
		case "slow_down":
			interval = min(60, interval+5)
			if ae.RetryAfter > interval {
				interval = min(60, ae.RetryAfter)
			}
		case "access_denied":
			return nil, ErrDenied
		case "expired_token":
			return nil, ErrExpired
		default:
			if ae.Status == 429 { // the per-IP flood guard
				interval = min(60, max(interval, ae.RetryAfter))
				continue
			}
			if ae.Status >= 500 { // the hub restarts, or a proxy in front of it cannot reach it: as a network hiccup
				if time.Now().After(deadline) {
					return nil, ErrExpired
				}
				continue
			}
			return nil, err
		}
	}
}

func validate(r *PairResult) error {
	if !strings.HasPrefix(r.NodeToken, "sk-") || r.WSURL == "" {
		return errors.New("hub answer lacks nodeToken/wsUrl")
	}
	return nil
}

// SelectPublishers keeps the offered keys whose keyId was learned out of band (wanted, e.g. the pairing payload's
// "publishers"); missing are wanted keyIds the hub did not offer.
func SelectPublishers(offered []trust.Key, wanted []string) (accepted []trust.Key, unconfirmed []trust.Key, missing []string) {
	want := map[string]bool{}
	for _, w := range wanted {
		want[strings.ToLower(w)] = true
	}
	got := map[string]bool{}
	for _, k := range offered {
		if _, err := trust.NewKeyring([]trust.Key{k}); err != nil {
			continue // keyId does not match the key: never trusted
		}
		id := strings.ToLower(k.KeyID)
		if want[id] {
			accepted = append(accepted, k)
			got[id] = true
		} else {
			unconfirmed = append(unconfirmed, k)
		}
	}
	for _, w := range wanted {
		if !got[strings.ToLower(w)] {
			missing = append(missing, w)
		}
	}
	return accepted, unconfirmed, missing
}

// Payload is the pairing QR payload (docs/PAIRING.md): {"v":1,"hub","code","publishers","hubCertSha256"}. Without
// "code" the node uses the device flow.
type Payload struct {
	V             int      `json:"v"`
	Hub           string   `json:"hub"`
	Code          string   `json:"code,omitempty"`
	Publishers    []string `json:"publishers,omitempty"`
	HubCertSHA256 string   `json:"hubCertSha256,omitempty"`
}

// ParsePayload reads a QR payload.
func ParsePayload(s string) (*Payload, error) {
	var p Payload
	if err := json.Unmarshal([]byte(s), &p); err != nil {
		return nil, fmt.Errorf("pairing payload: %w", err)
	}
	if p.V != 1 || Origin(p.Hub) == "" {
		return nil, errors.New(`pairing payload: want {"v":1,"hub":"https://…",…}`)
	}
	return &p, nil
}
