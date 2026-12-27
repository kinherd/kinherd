// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// The container HEALTHCHECK runs `kinherd-mqtt-bridge healthcheck`: exit 0 healthy, 1 not, 2 bad usage.
func TestHealthcheckCommand(t *testing.T) {
	var healthy atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
			return
		}
		if !healthy.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"status":"disconnected","mqtt":false}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok","mqtt":true}`))
	}))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")
	dir := t.TempDir()
	cfg := func(name, listen string) string {
		p := filepath.Join(dir, name)
		// The healthcheck reads only health.listen: a config without readable secrets still works.
		y := "hub: {url: https://h, keyFile: /nonexistent}\nmqtt: {url: mqtt://b}\nhealth: {listen: '" + listen + "'}\n"
		if err := os.WriteFile(p, []byte(y), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, c := range []struct {
		name    string
		args    []string
		healthy bool
		want    int
	}{
		{"addr healthy", []string{"-addr", addr}, true, 0},
		{"addr unhealthy", []string{"-addr", addr}, false, 1},
		{"config listen", []string{"-config", cfg("ok.yaml", addr)}, true, 0},
		{"config listen unhealthy", []string{"-config", cfg("bad.yaml", addr)}, false, 1},
		{"listen off", []string{"-config", cfg("off.yaml", "off")}, true, 1},
		{"missing config", []string{"-config", filepath.Join(dir, "missing.yaml")}, true, 1},
		{"nothing listening", []string{"-addr", "127.0.0.1:1", "-timeout", "1s"}, true, 1},
		{"bad flag", []string{"-bogus"}, true, 2},
	} {
		healthy.Store(c.healthy)
		if got := healthcheck(c.args); got != c.want {
			t.Errorf("%s: exit %d, want %d", c.name, got, c.want)
		}
	}
}
