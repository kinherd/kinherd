// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/seed"
)

const adminKey = "admin-0123456789abcdef0123456789abcdef"

type env struct {
	t   *testing.T
	srv *Server
	st  *store.Store
	ts  *httptest.Server
	cfg config.Config
}

func newEnv(t *testing.T, mut func(*config.Config)) *env {
	t.Helper()
	cfg := config.Default()
	cfg.Name = "test-hub"
	cfg.AdminKey = adminKey
	cfg.KeyPepper = "test-pepper"
	cfg.DataDir = t.TempDir()
	cfg.Admin.CookieSecure = true
	cfg.TrustedPrefixes = []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128")}
	if mut != nil {
		mut(&cfg)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Seed(seed.Registry); err != nil {
		t.Fatal(err)
	}
	srv := New(cfg, st, Build{Version: "test", Commit: "abc123"})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() { srv.Drain(); srv.nodes.WaitSessions(5 * time.Second); ts.Close(); st.Close() })
	return &env{t: t, srv: srv, st: st, ts: ts, cfg: cfg}
}

func (e *env) key(name, kind string, scopes []string, rate int) string {
	e.t.Helper()
	reach := ""
	if e.cfg.Market.Enabled && kind == store.KindClient { // newMarketEnv: client keys opt in to other owners' listings
		reach = store.ReachMarket
	}
	_, secret, err := e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: name, Kind: kind, Scopes: scopes, RatePerMin: rate, Reach: reach})
	if err != nil {
		e.t.Fatal(err)
	}
	return secret
}

// node connects a fake node with the given models and waits until the hub routes to them.
func (e *env) node(name string, o fakenode.Options) {
	e.t.Helper()
	o.HubURL, o.Token = e.ts.URL, e.key(name, "node", nil, 0)
	if o.Models == nil {
		o.Models = fakenode.DefaultModels()
	}
	ctx, cancel := context.WithCancel(context.Background())
	e.t.Cleanup(cancel)
	go func() { _ = fakenode.Run(ctx, o) }()
	for i := 0; i < 300; i++ {
		if e.srv.Nodes().Has(o.Models[0].ID) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.t.Fatalf("node %s never connected", name)
}

type resp struct {
	status int
	header http.Header
	body   []byte
}

func (r resp) json(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(r.body, &m); err != nil {
		t.Fatalf("not JSON (%d): %s", r.status, r.body)
	}
	return m
}

func (e *env) do(method, path, key string, body []byte, hdr ...string) resp {
	e.t.Helper()
	req, _ := http.NewRequest(method, e.ts.URL+path, bytes.NewReader(body))
	if body == nil {
		req.Body = nil
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		if hdr[i] == "Host" {
			req.Host = hdr[i+1]
			continue
		}
		req.Header.Set(hdr[i], hdr[i+1])
	}
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := c.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return resp{res.StatusCode, res.Header, b}
}

func jpegBytes(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for i := range img.Pix {
		img.Pix[i] = byte(i)
	}
	img.Set(1, 1, color.White)
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func errCode(t *testing.T, r resp) string {
	t.Helper()
	m := r.json(t)
	e, _ := m["error"].(map[string]any)
	if e == nil {
		t.Fatalf("no error object (%d): %s", r.status, r.body)
	}
	return e["code"].(string)
}

func textModel() []protocol.Model {
	return []protocol.Model{{ID: "stub-text", Version: "1", Task: "text-embedding", Backend: "stub-cpu", State: "loaded"}}
}

func storeFilterModel(m string) store.Filter { return store.Filter{Model: m} }

func storeEntry(email, name string) store.WaitlistEntry {
	return store.WaitlistEntry{Email: email, Name: name}
}
