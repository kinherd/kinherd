// SPDX-License-Identifier: Apache-2.0

package bridge

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"
)

// apiError is a failure in the hub's schema {"error":{"code","message"}}, also used for the bridge's own errors.
type apiError struct {
	Status  int    `json:"status,omitempty"` // HTTP-style status (0: the hub was not reached)
	Code    string `json:"code"`
	Message string `json:"message"`

	retryAfter time.Duration // from the hub's Retry-After
}

func (e *apiError) Error() string { return fmt.Sprintf("%d %s: %s", e.Status, e.Code, e.Message) }

func errorf(status int, code, f string, a ...any) *apiError {
	return &apiError{Status: status, Code: code, Message: fmt.Sprintf(f, a...)}
}

// runResult is the subset of the hub's run answer the bridge uses; Output is passed through.
type runResult struct {
	Model struct {
		ID      string `json:"id"`
		Version string `json:"version"`
	} `json:"model"`
	Output   map[string]json.RawMessage `json:"output"`
	Ms       float64                    `json:"ms"`
	Backend  string                     `json:"backend"`
	ServedBy string                     `json:"servedBy"`
	Via      string                     `json:"via"`
}

// hubClient calls POST /v1/models/{id}/run with the bridge's client key.
type hubClient struct {
	base    string
	key     string
	own     bool
	retries int
	timeout time.Duration
	http    *http.Client
	ua      string
	sleep   func(context.Context, time.Duration) error // replaced in tests
	wait    func(context.Context) error                // the bridge's rate limiter, taken before every retry
}

func newHubClient(c HubConfig, version string) (*hubClient, error) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConnsPerHost = 8
	if c.CAFile != "" {
		pem, err := os.ReadFile(c.CAFile)
		if err != nil {
			return nil, fmt.Errorf("hub.caFile: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("hub.caFile: no PEM certificates")
		}
		tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	return &hubClient{
		base: c.URL, key: c.key, own: *c.OwnNodesOnly, retries: *c.Retries,
		timeout: time.Duration(c.TimeoutSec) * time.Second,
		// The hub never redirects a run; following one would resend the key elsewhere.
		http: &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		ua:   "kinherd-mqtt-bridge/" + version,
		sleep: func(ctx context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-t.C:
				return nil
			}
		},
	}, nil
}

// Run sends one image to a model, retrying transient failures (429, 502, 503, 504, network) with backoff.
// The caller takes a rate-limit slot for the first attempt; each retry takes its own (h.wait).
func (h *hubClient) Run(ctx context.Context, model string, image []byte) (*runResult, error) {
	reqID := newID()
	var last error
	for attempt := 0; attempt <= h.retries; attempt++ {
		if attempt > 0 {
			d := time.Duration(1<<(attempt-1)) * 500 * time.Millisecond
			var ae *apiError
			if errors.As(last, &ae) && ae.retryAfter > 0 {
				d = min(ae.retryAfter, 10*time.Second)
			}
			if err := h.sleep(ctx, d); err != nil {
				return nil, last
			}
			if h.wait != nil {
				if err := h.wait(ctx); err != nil {
					return nil, last
				}
			}
		}
		r, err := h.once(ctx, model, image, reqID)
		if err == nil {
			return r, nil
		}
		last = err
		if !retryable(err) || ctx.Err() != nil {
			break
		}
	}
	return nil, last
}

func retryable(err error) bool {
	var ae *apiError
	if errors.As(err, &ae) {
		switch ae.Status {
		case 429:
			return ae.Code != "quota_exceeded" // a daily quota does not recover within a retry
		case 502, 503, 504:
			return true
		case 0: // network; not a timeout: the node may still be running the job, so sending it again doubles the work
			return ae.Code != "hub_timeout"
		}
	}
	return false
}

func (h *hubClient) once(ctx context.Context, model string, image []byte, reqID string) (*runResult, error) {
	ctx, cancel := context.WithTimeout(ctx, h.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.base+"/v1/models/"+url.PathEscape(model)+"/run", bytes.NewReader(image))
	if err != nil {
		return nil, errorf(500, "internal", "%v", err)
	}
	req.Header.Set("Authorization", "Bearer "+h.key)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("User-Agent", h.ua)
	req.Header.Set("X-Request-ID", reqID)
	if h.own {
		// Market listings cost at least market.minPrice (> 0); the owner's own nodes are free. A price ceiling of
		// 0 therefore keeps every run on the key owner's own devices, whatever the market offers.
		req.Header.Set("X-Max-Price", "0")
	}
	resp, err := h.http.Do(req)
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return nil, &apiError{Status: 0, Code: "hub_timeout", Message: "the hub did not answer in time"}
		}
		return nil, &apiError{Status: 0, Code: "hub_unavailable", Message: "hub unreachable: " + scrubErr(err)}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, &apiError{Status: 0, Code: "hub_unavailable", Message: "reading the hub's answer: " + err.Error()}
	}
	if resp.StatusCode/100 != 2 {
		var e struct {
			Error apiError `json:"error"`
		}
		ae := &apiError{Status: resp.StatusCode, Code: "http_" + strconv.Itoa(resp.StatusCode), Message: http.StatusText(resp.StatusCode)}
		if json.Unmarshal(body, &e) == nil && e.Error.Code != "" {
			ae.Code, ae.Message = e.Error.Code, e.Error.Message
		}
		ae.retryAfter = parseRetryAfter(resp.Header.Get("Retry-After"))
		return nil, ae
	}
	var r runResult
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, errorf(502, "bad_hub_answer", "the hub's answer is not JSON")
	}
	return &r, nil
}

func parseRetryAfter(v string) time.Duration {
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	return 0
}

// scrubErr drops URLs and addresses from a net/http error: errors end up on MQTT, and hosts and ports of the
// hub or Frigate are configuration, not something every broker subscriber needs to learn.
func scrubErr(err error) string {
	var oe *net.OpError
	if errors.As(err, &oe) && oe.Err != nil {
		return oe.Err.Error()
	}
	var de *net.DNSError
	if errors.As(err, &de) {
		return "name resolution failed"
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err.Error()
	}
	return err.Error()
}

func newID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
