// SPDX-License-Identifier: Apache-2.0

package server

import (
	"net/http"
	"strconv"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/clientip"
	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/sealing"
)

// Hosted mode (hosted: true, AIGW_HOSTED=1; docs/SERVER.md, "Hosted mode") is for a hub that serves the accounts of
// people who do not run it: the hub must never see a payload. Every route that carries a request body to a node
// refuses plaintext with 412 sealing_required, the plaintext OpenAI- and Anthropic-compatible APIs are off (the hub
// would have to read and translate the body), stored client addresses are truncated, the LAN listener, mDNS and
// audit.jsonl are off, and the marketplace runs only with a price table (config.validHosted). The refusals sit at the
// entry of each API and again at runOn, the one place every relayed body passes, so a route added later cannot relay
// plaintext either.

// sealingPointer tells a refused client how to seal. It says nothing about the hub: a hub that is not hosted answers
// with it too, when a request would run on another account's device.
const sealingPointer = "fetch the node's job key (GET /v1/sealing/keys), seal the body to it and POST it to " +
	"/v1/models/{id}/run with Content-Type " + sealing.ContentType + "; the Python client (kinherd.sealing) and the Go " +
	"package sealing do this, see docs/E2E.md; OpenAI apps go through kinherd proxy, see docs/PROXY.md"

// hostedOnly is why a hosted hub refuses.
const hostedOnly = "this hub runs in hosted mode and relays sealed requests only"

// refuseUnsealed answers 412 sealing_required in the API's error shape.
func refuseUnsealed(w http.ResponseWriter, fail func(http.ResponseWriter, apierr.Code, string), what string) {
	fail(w, apierr.SealingRequired, what+": "+hostedOnly+": "+sealingPointer)
}

// storedIP is a client address as the hub writes it to the audit log, account events, sessions and its own log:
// the /24 or /48 network in hosted mode, the address otherwise.
func (s *Server) storedIP(ip string) string {
	if s.cfg.Hosted {
		return clientip.Truncate(ip)
	}
	return ip
}

// hostedFeature is one row of the dashboard's hosted-mode card.
type hostedFeature struct {
	Name, State string
}

// hostedFeatures lists what hosted mode turns off or changes (nil when it is off).
func (s *Server) hostedFeatures() []hostedFeature {
	if !s.cfg.Hosted {
		return nil
	}
	a := s.cfg.Audit
	market := "off"
	if s.creditsMode() { // config.validHosted allows the market in hosted mode only with the price table
		market = "sealed only, prices per request (docs/CREDITS.md)"
	}
	return []hostedFeature{
		{"Unsealed relay (native run API, /v1/embed)", "off: 412 sealing_required"},
		{"OpenAI-compatible API (/openai/v1)", "off: 412 sealing_required"},
		{"Anthropic-compatible API (/anthropic/v1)", "off: 412 sealing_required"},
		{"Sealed relay and direct tickets", "on"},
		{"LAN listener and mDNS", "off"},
		{"Marketplace", market},
		{"audit.jsonl", "off"},
		{"Client IPs in the audit log, account events, sessions and the log", "truncated to /24 (IPv4) or /48 (IPv6)"},
		{"Retention", strconv.Itoa(a.RetentionDays) + " days audit, " + strconv.Itoa(a.UsageDays) + " days daily usage, " + strconv.Itoa(a.AccountEventsDays) + " days account events, " +
			strconv.Itoa(signinDays) + " days ended sign-ins and used or expired codes"},
	}
}

// logIP is the nodes manager's address rewrite for log lines (nil: unchanged).
func logIP(cfg config.Config) func(string) string {
	if !cfg.Hosted {
		return nil
	}
	return clientip.Truncate
}
