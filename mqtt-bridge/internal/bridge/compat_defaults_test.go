// SPDX-License-Identifier: Apache-2.0

package bridge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// An existing config written before allowPlainHTTP, the TLS-file check, the height bound and the Frigate path
// allowlist is refused with one message per setting to change, and the same config with those settings changed
// (hub.allowPlainHTTP, no TLS files next to mqtt://, a height in range, frigate.allowedPaths) loads and fetches
// the paths it fetched before, below the path of frigate.url; other paths on the Frigate host are refused.
func TestExistingConfigNeedsOptIns(t *testing.T) {
	frigate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("img:" + r.URL.RequestURI()))
	}))
	defer frigate.Close()

	dir := t.TempDir()
	tlsFile := func(name string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("not used with mqtt://"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	key := keyFile(t)
	old := fmt.Sprintf(`hub: {url: 'http://hub:8080', keyFile: %s}
mqtt: {url: 'mqtt://broker:1883', caFile: %s, certFile: %s, keyFile: %s}
frigate:
  url: %s/frigate
  rules: [{name: door, model: m, height: 123456}]
`, key, tlsFile("ca.pem"), tlsFile("cert.pem"), tlsFile("key.pem"), frigate.URL)
	_, err := ParseConfig([]byte(old))
	if err == nil {
		t.Fatal("a config with a plain http hub URL, TLS files next to mqtt:// and height 123456 loaded")
	}
	for _, want := range []string{"hub.allowPlainHTTP", "mqtt.caFile", "frigate.rules[0].height"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %s: %v", want, err)
		}
	}

	migrated := fmt.Sprintf(`hub: {url: 'http://hub:8080', keyFile: %s, allowPlainHTTP: true}
mqtt: {url: 'mqtt://broker:1883'}
frigate:
  url: %s/frigate
  allowedPaths: [/api/events/*/thumbnail.jpg, /api/*/latest.jpg, /clips/garden-1.jpg]
  rules: [{name: door, model: m, height: 1080}]
`, key, frigate.URL)
	cfg, err := ParseConfig([]byte(migrated))
	if err != nil {
		t.Fatalf("migrated config refused: %v", err)
	}
	if cfg.Hub.URL != "http://hub:8080" {
		t.Fatalf("hub.url = %q", cfg.Hub.URL)
	}
	b, err := New(cfg, "test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.mqttConfig(); err != nil {
		t.Fatalf("mqtt config: %v", err)
	}

	for _, p := range []string{
		"/frigate/api/events/1700000000.1-abc/snapshot.jpg?h=1080",
		"/frigate/api/events/1700000000.1-abc/thumbnail.jpg",
		"/frigate/api/garden/latest.jpg",
		"/frigate/clips/garden-1.jpg",
	} {
		body, err := b.fetch.Get(context.Background(), frigate.URL+p)
		if err != nil {
			t.Errorf("%s: %v", p, err)
		} else if string(body) != "img:"+p {
			t.Errorf("%s: body %q", p, body)
		}
	}
	for _, p := range []string{"/frigate/api/events/1700000000.1-abc/clip.mp4", "/other/x.jpg"} {
		_, err := b.fetch.Get(context.Background(), frigate.URL+p)
		var ae *apiError
		if !errors.As(err, &ae) || ae.Code != "url_not_allowed" {
			t.Errorf("%s: %v, want url_not_allowed", p, err)
		}
	}
}
