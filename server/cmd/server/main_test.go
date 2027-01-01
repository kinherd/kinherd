// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net"
	"net/http"
	"testing"

	"kinherd.dev/hub/server/internal/config"
)

func TestHealthAddr(t *testing.T) {
	for listen, want := range map[string]string{
		":8080":             "127.0.0.1:8080",
		"0.0.0.0:9000":      "127.0.0.1:9000",
		"[::]:9000":         "127.0.0.1:9000",
		"127.0.0.1:8080":    "127.0.0.1:8080",
		"[::1]:8080":        "[::1]:8080",
		"192.168.1.20:8080": "192.168.1.20:8080",
		"localhost:8080":    "localhost:8080",
		"":                  "127.0.0.1:8080",
	} {
		if got := healthAddr(listen); got != want {
			t.Errorf("healthAddr(%q) = %q, want %q", listen, got, want)
		}
	}
}

func TestHealthcheckOnIPv6Loopback(t *testing.T) {
	ln, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skip("no IPv6 loopback here:", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(http.ResponseWriter, *http.Request) {})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	if code := healthcheck(config.Config{Listen: ln.Addr().String()}); code != 0 {
		t.Errorf("exit %d for a hub on %s", code, ln.Addr())
	}
}
