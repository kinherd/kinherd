// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
)

func TestWelcomeAdvertisesLAN(t *testing.T) {
	pin := strings.Repeat("ab", 32)
	e := newEnv(t, func(c *config.Config) {
		c.LAN.URLs = []string{"wss://192.168.20.20:8443/v1/nodes/connect"}
		c.LAN.CertSha256 = pin
	})
	var w atomic.Value
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = fakenode.Run(ctx, fakenode.Options{HubURL: e.ts.URL, Token: e.key("lan-node", "node", nil, 0), Name: "n",
			Models: fakenode.DefaultModels(), OnWelcome: func(x protocol.Welcome) { w.Store(x) }})
	}()
	for i := 0; i < 300 && w.Load() == nil; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	got, _ := w.Load().(protocol.Welcome)
	if len(got.LAN) != 1 || got.LAN[0].URL != "wss://192.168.20.20:8443/v1/nodes/connect" || got.LAN[0].CertSha256 != pin {
		t.Fatalf("welcome lan = %+v", got.LAN)
	}
	// re-detected addresses replace the list for the next welcome
	e.srv.SetLANURLs([]string{"wss://10.0.0.9:8444/v1/nodes/connect"})
	if l := e.srv.LANEndpoints(); len(l) != 1 || l[0].URL != "wss://10.0.0.9:8444/v1/nodes/connect" || l[0].CertSha256 != pin {
		t.Fatalf("after SetLANURLs: %+v", l)
	}
	// without lan.urls the field is omitted
	if eps := lanEndpoints(config.Default()); eps != nil {
		t.Fatalf("default lan = %+v", eps)
	}
}

func TestLANHandlerServesOnlyNodePaths(t *testing.T) {
	e := newEnv(t, nil)
	lan := httptest.NewServer(e.srv.LANHandler())
	defer lan.Close()
	nodeKey := e.key("box", "node", nil, 0)
	get := func(path, key string) int {
		req, _ := http.NewRequest("GET", lan.URL+path, nil)
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if c := get("/healthz", ""); c != 200 {
		t.Errorf("/healthz = %d", c)
	}
	if c := get("/v1/publishers", nodeKey); c != 200 {
		t.Errorf("/v1/publishers = %d", c)
	}
	for _, p := range []string{"/admin", "/admin/", "/v1/admin/keys", "/v1/chat/completions", "/v1/models", "/public/v1/registry", "/v1/nodes/pairing"} {
		if c := get(p, adminKey); c != 404 {
			t.Errorf("%s on the LAN listener = %d, want 404", p, c)
		}
	}
}

func TestAddDeviceShowsLANFingerprint(t *testing.T) {
	e := newEnv(t, func(c *config.Config) {
		c.LAN.URLs = []string{"wss://192.168.20.20:8443/v1/nodes/connect"}
		c.LAN.CertSha256 = "3f2a9c1b77d0e415" + strings.Repeat("0", 48)
	})
	b := login(t, e)
	st, page, _ := b.get("/admin/devices/add")
	if st != 200 || !strings.Contains(page, "3F2A-9C1B-77D0-E415-"+strings.TrimSuffix(strings.Repeat("0000-", 12), "-")) || !strings.Contains(page, "wss://192.168.20.20:8443/v1/nodes/connect") {
		t.Fatalf("add device page (%d) lacks the LAN fingerprint/endpoints", st)
	}
}

func TestLANListenerIgnoresProxyHeaders(t *testing.T) {
	req := httptest.NewRequest("GET", "/healthz", nil)
	req.RemoteAddr = "192.168.100.78:51000"
	req.Header.Set("X-Forwarded-For", "203.0.113.7")
	req.Header.Set("CF-Connecting-IP", "203.0.113.8")
	if ip := lanIPs.Resolve(req).IP; ip != "192.168.100.78" {
		t.Fatalf("LAN client resolved to %s, want the TCP peer", ip)
	}
}

func TestLANListenerPairing(t *testing.T) {
	e := newEnv(t, nil)
	lan := httptest.NewServer(e.srv.LANHandler())
	defer lan.Close()
	post := func(path, body string) (int, string) {
		req, _ := http.NewRequest("POST", lan.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-For", "203.0.113.9") // ignored: nothing proxies the LAN listener
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	// a node that found the hub over mDNS pairs here (device flow start answers with a user code)
	if st, body := post("/v1/nodes/pair/device", `{"name":"pi","device":{"model":"Pi 5"}}`); st != 200 || !strings.Contains(body, "userCode") {
		t.Fatalf("device flow on the LAN listener: %d %s", st, body)
	}
	// the global cap holds across client addresses
	e.srv.pubLimit = newWindowLimiter()
	for i := 0; i < lanPairingCaps["/v1/nodes/pair"]; i++ {
		e.srv.pubLimit.allow("lan:/v1/nodes/pair", lanPairingCaps["/v1/nodes/pair"], 10*time.Minute)
	}
	if st, _ := post("/v1/nodes/pair", `{"code":"AAAAAAAA"}`); st != 429 {
		t.Fatalf("pairing past the global LAN cap = %d, want 429", st)
	}
}
