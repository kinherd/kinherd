// SPDX-License-Identifier: Apache-2.0

package hub

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// ReachedHub stays false while every dial of the public URL fails at the network level (refused, a proxy's
// 502/503/504) and becomes true once a dial got past it (a TLS pin failure, another HTTP answer).
func TestReachedHubOnlyPastTheNetwork(t *testing.T) {
	closed, _ := net.Listen("tcp", "127.0.0.1:0")
	refused := "ws://" + closed.Addr().String() + "/v1/nodes/connect"
	closed.Close()
	answer := func(code int) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "x", code) }))
		t.Cleanup(srv.Close)
		return "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/nodes/connect"
	}
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	t.Cleanup(tlsSrv.Close)
	wrongPin := "wss" + strings.TrimPrefix(tlsSrv.URL, "https") + "/v1/nodes/connect"
	for _, c := range []struct {
		name, url, pin string
		reached        bool
	}{
		{"refused", refused, "", false},
		{"proxy 502", answer(502), "", false},
		{"proxy 503", answer(503), "", false},
		{"pin mismatch", wrongPin, strings.Repeat("ab", 32), true},
		{"404", answer(404), "", true},
	} {
		l := &Link{URL: c.url, CertSHA256: c.pin, Token: "sk-kinherd-node", Name: "box", AppVersion: "test", Backend: &fakeBackend{}, MaxInFlight: 1}
		ctx, cancel := context.WithCancel(context.Background())
		go l.Run(ctx)
		s := waitState(t, l, func(s LinkStatus) bool { return s.State == StateBackoff }, c.name+": first failed round")
		cancel()
		if s.ReachedHub != c.reached {
			t.Errorf("%s: ReachedHub %v, want %v (%s)", c.name, s.ReachedHub, c.reached, s.LastError)
		}
	}
	// the classifier itself
	if !dialUnreachable(fmt.Errorf("x: %w", &net.DNSError{Err: "no such host", Name: "hub.example"}), nil) {
		t.Error("DNS failure counted as reached")
	}
	if dialUnreachable(errors.New("tls: certificate pin mismatch"), nil) || dialUnreachable(context.DeadlineExceeded, nil) {
		t.Error("an unknown error counted as unreachable")
	}
}
