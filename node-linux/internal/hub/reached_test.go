// SPDX-License-Identifier: Apache-2.0

package hub

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// ReachedHub stays false while every dial fails at the network level (refused, a connect that never completes, a
// gateway's or CDN's "origin down" answer) and becomes true once a dial got past it (a TLS pin failure on the
// public URL, another HTTP answer). On a LAN endpoint only a pinned TLS answer counts.
func TestReachedHubOnlyPastTheNetwork(t *testing.T) {
	closed, _ := net.Listen("tcp", "127.0.0.1:0")
	refused := "ws://" + closed.Addr().String() + "/v1/nodes/connect"
	closed.Close()
	answer := func(code int) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "x", code) }))
		t.Cleanup(srv.Close)
		return "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/nodes/connect"
	}
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "x", 404) }))
	t.Cleanup(tlsSrv.Close)
	tlsURL := "wss" + strings.TrimPrefix(tlsSrv.URL, "https") + "/v1/nodes/connect"
	sum := sha256.Sum256(tlsSrv.Certificate().Raw)
	pin := hex.EncodeToString(sum[:])
	type tc struct {
		name, url, pin string
		lan            []Endpoint
		reached        bool
	}
	cases := []tc{
		{"refused", refused, "", nil, false},
		{"pin mismatch", tlsURL, strings.Repeat("ab", 32), nil, true},
		{"404", answer(404), "", nil, true},
		{"500", answer(500), "", nil, true},
		// a LAN-only node (public URL refused): a pinned LAN answer proves the hub's listener, a wrong pin does not
		{"LAN pinned answer", refused, "", []Endpoint{{URL: tlsURL, CertSHA256: pin}}, true},
		{"LAN wrong pin", refused, "", []Endpoint{{URL: tlsURL, CertSHA256: strings.Repeat("ab", 32)}}, false},
	}
	for _, code := range []int{502, 503, 504, 520, 521, 522, 523, 524, 530} {
		cases = append(cases, tc{"gateway " + strconv.Itoa(code), answer(code), "", nil, false})
	}
	// a TCP connect that never completes (SYN dropped: host down, firewall): the handshake timeout ends the request
	// first, so the error is the context's deadline, not a dial error
	hang := func(ctx context.Context, _, _ string) (net.Conn, error) { <-ctx.Done(); return nil, ctx.Err() }
	cases = append(cases, tc{"connect timeout", refused, "", nil, false})
	for _, c := range cases {
		l := &Link{URL: c.url, CertSHA256: c.pin, LAN: c.lan, Token: "sk-kinherd-node", Name: "box", AppVersion: "test",
			Backend: &fakeBackend{}, MaxInFlight: 1, HandshakeTimeout: time.Second}
		if c.name == "connect timeout" {
			l.dial = hang
		}
		ctx, cancel := context.WithCancel(context.Background())
		go l.Run(ctx)
		s := waitState(t, l, func(s LinkStatus) bool { return s.State == StateBackoff }, c.name+": first failed round")
		cancel()
		if s.ReachedHub != c.reached {
			t.Errorf("%s: ReachedHub %v, want %v (%s)", c.name, s.ReachedHub, c.reached, s.LastError)
		}
	}
}
