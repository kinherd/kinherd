// SPDX-License-Identifier: Apache-2.0

package hub

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A LAN endpoint (pinned certificate) that refuses the node's dial with 401, 403 or 429 does not end the round:
// the node goes on to the public URL at once instead of backing off and starting with the LAN again.
func TestLANRefusalTriesThePublicURL(t *testing.T) {
	for _, code := range []int{401, 403, 429} {
		lanSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "refused", code)
		}))
		sum := sha256.Sum256(lanSrv.Certificate().Raw)
		ep := Endpoint{URL: "wss" + strings.TrimPrefix(lanSrv.URL, "https") + "/v1/nodes/connect", CertSHA256: hex.EncodeToString(sum[:])}
		pub := newHub(t)
		l := &Link{URL: pub.url(), Token: "sk-kinherd-node", Name: "box", AppVersion: "test", Backend: &fakeBackend{}, MaxInFlight: 1,
			LAN: []Endpoint{ep}}
		ctx, cancel := context.WithCancel(context.Background())
		go l.Run(ctx)
		select {
		case c := <-pub.conns:
			if hello := readJSON(t, c); hello["type"] != "hello" {
				t.Fatalf("%d: hello %v", code, hello)
			}
			write(t, c, map[string]any{"type": "welcome", "hub": "pub-hub", "heartbeatSec": 30, "node": "box",
				"lan": []map[string]string{{"url": ep.URL, "certSha256": ep.CertSHA256}}})
			s := waitState(t, l, func(s LinkStatus) bool { return s.State == StateConnected }, "public connection")
			if s.Via != "public" {
				t.Fatalf("%d: %+v", code, s)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("LAN %d: the public URL was not tried (status %+v)", code, l.Status())
		}
		cancel()
		lanSrv.Close()
	}
}
