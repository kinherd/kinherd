// SPDX-License-Identifier: Apache-2.0

package bridge

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// An existing config keeps working with the default settings: a plain http hub URL on a non-loopback host,
// mqtt:// next to TLS files (which mqtt:// does not use), a Frigate URL with a path prefix and a large snapshot
// height load as before, and every path on the Frigate host is fetched, not only the event snapshots.
func TestExistingConfigKeepsDefaults(t *testing.T) {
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
	yaml := fmt.Sprintf(`hub: {url: 'http://hub:8080', keyFile: %s}
mqtt: {url: 'mqtt://broker:1883', caFile: %s, certFile: %s, keyFile: %s}
frigate:
  url: %s/frigate
  rules: [{name: door, model: m, height: 123456}]
`, keyFile(t), tlsFile("ca.pem"), tlsFile("cert.pem"), tlsFile("key.pem"), frigate.URL)

	cfg, err := ParseConfig([]byte(yaml))
	if err != nil {
		t.Fatalf("existing config refused: %v", err)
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
		"/frigate/api/events/1700000000.1-abc/snapshot.jpg?h=123456",
		"/frigate/api/events/1700000000.1-abc/clip.mp4",
		"/frigate/api/events/1700000000.1-abc/thumbnail.jpg",
		"/frigate/api/garden/latest.jpg",
		"/frigate/clips/garden-1.jpg",
		"/other/x.jpg",
	} {
		body, err := b.fetch.Get(context.Background(), frigate.URL+p)
		if err != nil {
			t.Errorf("%s: %v", p, err)
		} else if string(body) != "img:"+p {
			t.Errorf("%s: body %q", p, body)
		}
	}
}
