// SPDX-License-Identifier: Apache-2.0

package server

import (
	"net/http"
	"strings"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/clientip"
	"kinherd.dev/hub/server/internal/nodes"
	"kinherd.dev/hub/server/internal/protocol"
)

// Local only and the path indicator (docs/SERVER.md, "Local only and the path indicator").
//
// A request is LOCAL when neither the request nor the node path leaves the owner's LAN:
//   - client → hub: the client's address (after the trusted-proxy rules of clientip) is private (RFC 1918, ULA,
//     link-local, loopback) and the request did not pass through Cloudflare (no Cloudflare edge hop, no CF-*
//     headers), and
//   - hub → node: the node's link came in over the LAN the same way (the LAN listener or a private address on
//     the main listener), or the node is an HTTPS node at a private IP literal;
//   - or the client went straight to a node's private LAN endpoint with a ticket (direct-lan), or used the same
//     device (ipc, reported by the Android client library itself).
//
// Everything else is "cloud": a relay with either half over the public URL (hub-public), a direct endpoint that
// is not a private address (direct-public), and the OpenAI-compatible passthrough to an upstream provider
// (cloud-provider).

// Response headers of every served answer (and X-AIGW-Path-Missing on a not_local refusal).
const (
	HeaderPath        = "X-AIGW-Path"         // local | cloud
	HeaderPathDetail  = "X-AIGW-Path-Detail"  // ipc | direct-lan | hub-lan | hub-public | direct-public | cloud-provider
	HeaderPathMissing = "X-AIGW-Path-Missing" // comma-separated: client-lan, node-lan, no-cloud
)

// What a local-only request lacked (X-AIGW-Path-Missing).
const (
	missingClientLAN = "client-lan" // the client reached the hub over the public URL / Cloudflare
	missingNodeLAN   = "node-lan"   // no eligible node is linked to the hub over the LAN
	missingNoCloud   = "no-cloud"   // the request needs a cloud provider
)

// writePathHeaders sets the path headers from ri (call before the status line is written).
func writePathHeaders(w http.ResponseWriter, ri *reqInfo) {
	if ri.path != "" {
		w.Header().Set(HeaderPath, protocol.PathClass(ri.path))
		w.Header().Set(HeaderPathDetail, ri.path)
	}
	if len(ri.missing) > 0 {
		w.Header().Set(HeaderPathMissing, strings.Join(ri.missing, ","))
	}
}

// notLocal records what was missing and returns the not_local error for a local-only key.
func notLocal(ri *reqInfo, msg string, missing ...string) (*apierr.Code, string) {
	for _, m := range missing {
		if !containsStr(ri.missing, m) {
			ri.missing = append(ri.missing, m)
		}
	}
	c := apierr.NotLocal
	return &c, "this key is local only: " + msg
}

const clientNotLANMsg = "the request reached the hub over the public URL (Cloudflare or a public address), not the LAN; call the hub's LAN address from the owner's network"

func containsStr(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

// worsePath combines the paths of several runs of one request (an embeddings batch): any cloud part makes the
// whole request cloud.
func worsePath(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	case !protocol.PathLocal(b):
		return b
	default:
		return a
	}
}

// localRelayOffers keeps the offers a local-only key may use over the relay: the client must have reached the
// hub over the LAN, and only nodes linked over the LAN count.
func localRelayOffers(ri *reqInfo, id string, os []offer) ([]offer, *apierr.Code, string) {
	var keep []offer
	for _, o := range os {
		if o.lan {
			keep = append(keep, o)
		}
	}
	var missing []string
	var why []string
	if !ri.lan {
		missing, why = append(missing, missingClientLAN), append(why, clientNotLANMsg)
	}
	if len(keep) == 0 {
		missing, why = append(missing, missingNodeLAN), append(why, "no node serving "+id+" is linked to the hub over the LAN (they use the public URL)")
	}
	if len(missing) > 0 {
		c, m := notLocal(ri, strings.Join(why, "; and "), missing...)
		return nil, c, m
	}
	return keep, nil, ""
}

const localHint = "call the hub's LAN address from the owner's network, or let the node link to the hub over the LAN (docs/SERVER.md, \"Local only\")"

// keepPrivate drops the endpoints of near that are not private IP literals and reports whether any is left.
func keepPrivate(dn nodes.DirectNode, near []bool) bool {
	any := false
	for i := range near {
		if near[i] && (i >= len(dn.Hosts) || !clientip.PrivateAddr(dn.Hosts[i])) {
			near[i] = false
		}
		any = any || near[i]
	}
	return any
}

// directPath is the path of direct endpoint i of dn: direct-lan for a private address, else direct-public.
func directPath(dn nodes.DirectNode, i int) string {
	if i < len(dn.Hosts) && clientip.PrivateAddr(dn.Hosts[i]) {
		return protocol.PathDirectLAN
	}
	return protocol.PathDirectPublic
}

// directPathOfIP is the path of a direct use the node reported from client address ip: direct-lan for a private
// address, else direct-public.
func directPathOfIP(ip string) string {
	if a, ok := parseAddr(ip); ok && clientip.PrivateAddr(a) {
		return protocol.PathDirectLAN
	}
	return protocol.PathDirectPublic
}
