// SPDX-License-Identifier: Apache-2.0

package sealing

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Client runs sealed jobs through a hub's relay (docs/E2E.md §6): it fetches the model's job keys, trusts one
// against its pins, seals, posts and opens the answer. Not part of the node-linux copy.
type Client struct {
	Hub  string // https://hub.example.com
	Key  string // client API key
	HTTP *http.Client
	// Pins maps node name → device fingerprint (≥ 20 hex). A node without a pin is refused unless TrustOnFirstUse
	// is set, which pins its fingerprint on first use (call Pinned to save them). A caller that holds pins should
	// keep TrustOnFirstUse off: a hub that hides every pinned node would otherwise push it to a key it chose.
	Pins            map[string]string
	TrustOnFirstUse bool
	Now             func() time.Time

	mu sync.Mutex
}

// Answer is a sealed run's outcome: the HTTP status, the hub's clear metadata (servedBy, via, path, price,
// charged, usage, error.code) and the node's opened JSON body (nil: an error before the node opened the request).
type Answer struct {
	Status     int
	RetryAfter string // the hub's Retry-After header
	Meta       map[string]any
	Body       []byte
}

// Code is the answer's readable error code, "" without one.
func (a *Answer) Code() string {
	e, _ := a.Meta["error"].(map[string]any)
	code, _ := e["code"].(string)
	return code
}

// PlainErrorCodes are the error codes an answer to a sealed request may carry without a sealed body: the envelope
// checks before opening (docs/E2E.md §7) and errors the hub produces itself. Any other unsealed answer is refused.
var PlainErrorCodes = map[string]bool{
	"sealed_invalid": true, "sealed_stale": true, "sealed_replay": true, "job_key_unknown": true,
	"unauthorized": true, "forbidden": true, "model_forbidden": true, "model_not_found": true, "not_found": true,
	"payload_too_large": true, "length_required": true, "unsupported_media_type": true, "rate_limited": true,
	"quota_exceeded": true, "busy": true, "token_rate_limited": true, "insufficient_credits": true,
	"max_price_exceeded": true, "budget_exceeded": true, "market_disabled": true, "not_local": true,
	"peer_unavailable": true, "unavailable": true, "timeout": true, "client_closed_request": true,
	"internal": true, "bad_request": true, "loop_detected": true, "node_pending": true,
}

// ErrNoTrustedKey: no node serving the model has a job key this client trusts.
var ErrNoTrustedKey = errors.New("no node with a trusted job key serves this model")

// ErrOutcomeUnknown: the request was sent and no answer of the hub came back. It may have run: do not repeat it blindly.
var ErrOutcomeUnknown = errors.New("outcome_unknown")

// KeysError is a hub's refusal to name the job keys of a model: nothing was sealed or sent.
type KeysError struct {
	Status     int
	RetryAfter string
	Body       []byte
}

func (e *KeysError) Error() string {
	return fmt.Sprintf("GET /v1/sealing/keys: %d %s", e.Status, bytes.TrimSpace(e.Body))
}

// envelopeRoom is what a request envelope may add to its body: 104 bytes and the content type (docs/E2E.md §3).
const envelopeRoom = 256

// KeyEntry is one element of GET /v1/sealing/keys.
type KeyEntry struct {
	Node        string `json:"node"`
	JobKey      JobKey `json:"jobKey"`
	Fingerprint string `json:"fingerprint"`
	Short       string `json:"short"`
	// Price is what a run costs there, on a hub with credits (docs/CREDITS.md): nothing on an own device or one shared in
	// a group, else Credits per size class "S", "M" and "L". Empty on any other hub.
	Price struct {
		Own     bool                   `json:"own,omitempty"`
		Shared  bool                   `json:"shared,omitempty"`
		Credits map[string]json.Number `json:"credits,omitempty"`
	} `json:"price,omitzero"`
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// http is c.HTTP (or the default client) that refuses redirects: the key goes to no address but Hub.
func (c *Client) http() *http.Client {
	h := http.Client{}
	if c.HTTP != nil {
		h = *c.HTTP
	}
	h.CheckRedirect = func(*http.Request, []*http.Request) error {
		return fmt.Errorf("%w: the hub answered with a redirect, which is not followed", ErrInvalid)
	}
	return &h
}

func (c *Client) do(ctx context.Context, method, path, ct string, body []byte) (*http.Response, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.Hub, "/")+path, bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Key)
	if ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	res, err := c.http().Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, MaxEnvelope*2))
	return res, b, err
}

// Keys fetches the job keys of the nodes this key may use for model.
func (c *Client) Keys(ctx context.Context, model string) ([]KeyEntry, error) {
	return c.KeysFor(ctx, model, 0)
}

// KeysFor is Keys for a run with a body of size bytes: where a run's price depends on its size, the hub then names the
// nodes within the key's limit for it. 0: a small one.
func (c *Client) KeysFor(ctx context.Context, model string, size int) ([]KeyEntry, error) {
	if size > 0 {
		size += envelopeRoom
	}
	return c.keys(ctx, model, size)
}

// keys asks for the keys for an envelope of n bytes, 0 for one of unknown size.
func (c *Client) keys(ctx context.Context, model string, n int) ([]KeyEntry, error) {
	path := "/v1/sealing/keys?model=" + url.QueryEscape(model)
	if n > 0 {
		path += "&bytes=" + strconv.Itoa(n)
	}
	res, b, err := c.do(ctx, http.MethodGet, path, "", nil)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != 200 {
		return nil, &KeysError{res.StatusCode, res.Header.Get("Retry-After"), b}
	}
	var out struct {
		Keys []KeyEntry `json:"keys"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("GET /v1/sealing/keys: %w", err)
	}
	return out.Keys, nil
}

// pinFor is the pin that applies to k: the one stored for its node name, or else any stored pin that names its
// device key (a pinned device under a new name stays pinned). "" when k is not pinned.
func (c *Client) pinFor(k *KeyEntry) string {
	if p := c.Pins[k.Node]; p != "" {
		return p
	}
	for _, p := range c.Pins {
		if p != "" && k.JobKey.MatchesPin(p) {
			return p
		}
	}
	return ""
}

// trusted picks the key to seal to, leaving out the kids in refused. A pin always wins: when any offered node is pinned, only pinned nodes whose
// device key matches are eligible, and trust on first use is not used at all. Only when no offered node is pinned
// may TrustOnFirstUse pick the first valid key, which is then pinned.
func (c *Client) trusted(keys []KeyEntry, refused map[string]bool) (*KeyEntry, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var last error
	pinned := false
	for i := range keys {
		k := &keys[i]
		pin := c.pinFor(k)
		if pin == "" {
			continue
		}
		pinned = true
		if refused[k.JobKey.KID] {
			continue
		}
		if _, err := k.JobKey.Trust(c.now(), pin, false); err != nil {
			last = err
			continue
		}
		return k, nil
	}
	if pinned {
		return nil, fmt.Errorf("%w (%w)", ErrNoTrustedKey, last)
	}
	for i := range keys {
		k := &keys[i]
		fp, err := k.JobKey.Trust(c.now(), "", c.TrustOnFirstUse)
		if err != nil {
			last = err
			continue
		}
		if c.Pins == nil {
			c.Pins = map[string]string{}
		}
		c.Pins[k.Node] = fp // explicit TOFU: from now on this device key is required
		return k, nil
	}
	if last != nil {
		return nil, fmt.Errorf("%w (%w)", ErrNoTrustedKey, last)
	}
	return nil, ErrNoTrustedKey
}

// Pinned returns a copy of the pins (including those learnt by trust on first use), to persist.
func (c *Client) Pinned() map[string]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]string, len(c.Pins))
	for k, v := range c.Pins {
		out[k] = v
	}
	return out
}

// Run seals body (of media type contentType) to a trusted node serving model and returns the opened answer.
//
// Two refusals come before anything ran and lead on to the next trusted key: job_key_unknown (after the keys were fetched
// again, once) and unsupported_media_type without a sealed body (a node that cannot open sealed chat). Every other answer
// and error is returned as it is: the request may have run. Several runs on one model: see Batch.
func (c *Client) Run(ctx context.Context, model, contentType string, body []byte) (*Answer, error) {
	b, err := c.Batch(ctx, model, len(body))
	if err != nil {
		return nil, err
	}
	return b.Run(ctx, contentType, body)
}

// RunKeys is Run with the keys that Keys returned for model, for several runs in a row that learn nothing from each other.
func (c *Client) RunKeys(ctx context.Context, keys []KeyEntry, model, contentType string, body []byte) (*Answer, error) {
	refused := map[string]bool{}
	var last *Answer
	for again := true; ; {
		k, err := c.trusted(keys, refused)
		if err != nil {
			if last != nil { // no other key is left: the last refusal says why
				return last, nil
			}
			return nil, err
		}
		if last, err = c.send(ctx, k, model, contentType, body); err != nil {
			return nil, err
		}
		if last.Body != nil {
			return last, nil
		}
		switch last.Code() {
		case "job_key_unknown":
			if again {
				again = false
				if keys, err = c.Keys(ctx, model); err != nil {
					return nil, err
				}
			}
		case "unsupported_media_type":
		default:
			return last, nil
		}
		refused[k.JobKey.KID] = true
	}
}

// send seals body to k, posts it and opens the answer.
func (c *Client) send(ctx context.Context, k *KeyEntry, model, contentType string, body []byte) (*Answer, error) {
	pub, err := k.JobKey.PublicKey()
	if err != nil {
		return nil, err
	}
	env, pending, err := SealRequest(pub, Binding{Node: k.Node, Model: model}, contentType, body, c.now())
	if err != nil {
		return nil, err
	}
	res, b, err := c.do(ctx, http.MethodPost, "/v1/models/"+url.PathEscape(model)+"/run", ContentType, env)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrOutcomeUnknown, err)
	}
	st := res.StatusCode
	a := &Answer{Status: st, RetryAfter: res.Header.Get("Retry-After"), Meta: map[string]any{}}
	if err := json.Unmarshal(b, &a.Meta); err != nil {
		return nil, fmt.Errorf("%w: the hub's address answered %d without JSON", ErrOutcomeUnknown, st)
	}
	s, _ := a.Meta["sealed"].(string)
	delete(a.Meta, "sealed")
	if s == "" {
		// Only an error before the node opened the request may be plain: never a success, and only with a code
		// the hub or the envelope check produces (docs/E2E.md §6–7).
		if st >= 200 && st < 300 {
			return nil, fmt.Errorf("%w: a %d answer without a sealed body", ErrInvalid, st)
		}
		if code := a.Code(); !PlainErrorCodes[code] {
			return nil, fmt.Errorf("%w: plain error %d %q, which only a sealed answer may carry", ErrInvalid, st, code)
		}
		return a, nil
	}
	renv, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("%w: sealed is not base64", ErrInvalid)
	}
	if _, a.Body, err = pending.OpenResponse(renv); err != nil {
		return nil, err
	}
	return a, nil
}
