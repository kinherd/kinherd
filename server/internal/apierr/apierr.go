// SPDX-License-Identifier: Apache-2.0

// Package apierr is the single error schema of the hub, byte-compatible with the phone hub's ApiError:
// {"error":{"code":"<machine code>","message":"<human text>"}} with a matching HTTP status. Codes are stable;
// messages may change. The OpenAI-compatible API uses the same object plus OpenAI's "type" and "param" keys, so
// both kinds of client can parse it.
package apierr

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
)

// Code is a stable machine-readable error code with its HTTP status.
type Code struct {
	Status int
	Name   string
}

// The phone hub's codes (app/src/main/java/dev/kinherd/app/api/ApiError.java), plus quota_exceeded.
var (
	BadRequest           = Code{400, "bad_request"}
	Unauthorized         = Code{401, "unauthorized"}
	Forbidden            = Code{403, "forbidden"}
	ModelForbidden       = Code{403, "model_forbidden"}
	NotFound             = Code{404, "not_found"}
	ModelNotFound        = Code{404, "model_not_found"}
	MethodNotAllowed     = Code{405, "method_not_allowed"}
	Conflict             = Code{409, "conflict"}
	Gone                 = Code{410, "gone"} // the resource is permanently gone (a closed public waitlist)
	LengthRequired       = Code{411, "length_required"}
	PayloadTooLarge      = Code{413, "payload_too_large"}
	UnsupportedMediaType = Code{415, "unsupported_media_type"}
	RateLimited          = Code{429, "rate_limited"}
	QuotaExceeded        = Code{429, "quota_exceeded"}
	Busy                 = Code{429, "busy"}
	Internal             = Code{500, "internal"}
	InferenceFailed      = Code{500, "inference_failed"}
	PeerUnavailable      = Code{502, "peer_unavailable"}
	Unavailable          = Code{503, "unavailable"}
	Timeout              = Code{504, "timeout"}
	LoopDetected         = Code{508, "loop_detected"}
	// ClientClosed is nginx's 499: the caller went away before the answer. It is only ever logged and counted
	// (the client is gone), and it is never blamed on a node.
	ClientClosed = Code{499, "client_closed_request"}

	// Device authorization flow (POST /v1/nodes/pair/device/token, RFC 8628 names).
	AuthorizationPending = Code{428, "authorization_pending"}
	SlowDown             = Code{429, "slow_down"}
	AccessDenied         = Code{403, "access_denied"}
	ExpiredToken         = Code{403, "expired_token"}
	NodePending          = Code{403, "node_pending"}
	// DeviceLimit: the account that owns the pairing already has as many devices as its limits allow (403, so a
	// polling node stops; the message says what to do). Distinct from access_denied: nobody denied the device.
	DeviceLimit = Code{403, "device_limit"}

	InsufficientCredits = Code{402, "insufficient_credits"}
	MaxPriceExceeded    = Code{402, "max_price_exceeded"}
	DuplicateRequest    = Code{409, "duplicate_request"}

	// Budgets and token limits (docs/SERVER.md, "Budgets, teams and alerts"): a key's or team's spend cap would be
	// exceeded (402, like the other credit errors; Retry-After until the window resets when the budget is
	// periodic), and a key's or team's tokens-per-minute limit is reached (429 with Retry-After).
	BudgetExceeded   = Code{402, "budget_exceeded"}
	TokenRateLimited = Code{429, "token_rate_limited"}

	// MarketDisabled: a marketplace-only endpoint while the hub's marketplace is off (market.enabled).
	MarketDisabled = Code{403, "market_disabled"}

	// NotLocal: the key is local only (docs/SERVER.md, "Local only") and this request cannot be served on a path
	// that stays on the owner's LAN; X-AIGW-Path-Missing lists what was missing (client-lan, node-lan, no-cloud).
	NotLocal = Code{409, "not_local"}
)

// Failure is an error on its way to the client: the code, the message and the Retry-After (0 = none).
type Failure struct {
	Code
	Message    string
	RetryAfter int
}

// Fail makes a Failure.
func Fail(c Code, format string, a ...any) *Failure {
	return &Failure{Code: c, Message: fmt.Sprintf(format, a...)}
}

// Retry sets the Retry-After in seconds.
func (f *Failure) Retry(sec int) *Failure { f.RetryAfter = sec; return f }

type body struct {
	Error detail `json:"error"`
}

type detail struct {
	Code    string  `json:"code"`
	Message string  `json:"message"`
	Type    string  `json:"type,omitempty"`
	Param   *string `json:"param,omitempty"`
}

// JSON is the error body for code c, exactly {"error":{"code":…,"message":…}}.
func JSON(c Code, msg string) []byte {
	b, _ := json.Marshal(body{detail{Code: c.Name, Message: msg}})
	return b
}

// HeaderShouldRetry is the response header the official OpenAI SDKs (Python, Node) read before their status-based
// retry rule: "false" stops the retry. Sent on answers that repeating the same request cannot change.
const HeaderShouldRetry = "X-Should-Retry"

// noRetry marks the answers that are the same however often they are sent. 409 not_local is the only one: the
// SDKs retry every 409 by default (max_retries 2), so a local-only refusal would otherwise be sent three times.
func noRetry(w http.ResponseWriter, c Code) {
	if c == NotLocal {
		w.Header().Set(HeaderShouldRetry, "false")
	}
}

// Write sends the error. Extra headers (Retry-After, Allow, WWW-Authenticate) are set by the caller first.
func Write(w http.ResponseWriter, c Code, msg string) {
	noRetry(w, c)
	writeRaw(w, c.Status, JSON(c, msg))
}

// WriteOpenAI sends the error with OpenAI's extra "type" field, so OpenAI SDKs show the message.
func WriteOpenAI(w http.ResponseWriter, c Code, msg string) {
	noRetry(w, c)
	writeRaw(w, c.Status, OpenAIJSON(c, msg))
}

// OpenAIJSON is the OpenAI-style error object (also sent as the last event of a stream that failed midway).
func OpenAIJSON(c Code, msg string) []byte {
	b, _ := json.Marshal(body{detail{Code: c.Name, Message: msg, Type: openAIType(c)}})
	return b
}

// RetryAfter sets Retry-After in seconds.
func RetryAfter(w http.ResponseWriter, sec int) {
	if sec < 1 {
		sec = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(sec))
}

func writeRaw(w http.ResponseWriter, status int, b []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

func openAIType(c Code) string {
	switch {
	case c.Status == 401:
		return "authentication_error"
	case c.Status == 403:
		return "permission_error"
	case c.Status == 404:
		return "not_found_error"
	case c.Status == 429:
		return "rate_limit_error"
	case c.Status >= 500:
		return "server_error"
	default:
		return "invalid_request_error"
	}
}

// ByName maps a code string back to its Code (for errors relayed from nodes); ok is false for unknown codes.
func ByName(name string) (Code, bool) {
	for _, c := range all {
		if c.Name == name {
			return c, true
		}
	}
	return Code{}, false
}

var all = []Code{BadRequest, Unauthorized, Forbidden, ModelForbidden, NotFound, ModelNotFound, MethodNotAllowed, Conflict, Gone,
	LengthRequired, PayloadTooLarge, UnsupportedMediaType, RateLimited, QuotaExceeded, Busy, Internal, InferenceFailed,
	PeerUnavailable, Unavailable, Timeout, LoopDetected, ClientClosed, InsufficientCredits, MaxPriceExceeded, DuplicateRequest, BudgetExceeded, TokenRateLimited, MarketDisabled, NotLocal}

// WriteAnthropic sends the error in the Anthropic API's shape ({"type":"error","error":{"type","message"}}), for
// the Anthropic-compatible routes (/anthropic/v1/…), so Anthropic SDKs and other Messages API clients show the message.
func WriteAnthropic(w http.ResponseWriter, c Code, msg string) {
	noRetry(w, c)
	writeRaw(w, c.Status, AnthropicJSON(c, msg))
}

// AnthropicJSON is the Messages API error object (also the data of a stream's error event). "code" keeps the
// hub's own error code next to the Messages API error type.
func AnthropicJSON(c Code, msg string) []byte {
	b, _ := json.Marshal(map[string]any{"type": "error", "error": map[string]string{"type": AnthropicType(c), "message": msg, "code": c.Name}})
	return b
}

// AnthropicType is the Messages API error type for a code.
func AnthropicType(c Code) string {
	switch c.Status {
	case 401:
		return "authentication_error"
	case 402:
		return "billing_error"
	case 403:
		return "permission_error"
	case 404:
		return "not_found_error"
	case 413:
		return "request_too_large"
	case 429:
		return "rate_limit_error"
	case 503:
		return "overloaded_error"
	case 504:
		return "timeout_error"
	}
	if c.Status >= 500 {
		return "api_error"
	}
	return "invalid_request_error"
}
