// SPDX-License-Identifier: Apache-2.0

package hub

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A LAN endpoint whose /healthz answers but whose WebSocket fails (a proxy without Upgrade, a firewall rule for one
// path): each failback that ends on the public URL again doubles the interval, instead of dropping the public
// link every FailbackEvery.
func TestFailbackToAFailingLANWebSocketBacksOff(t *testing.T) {
	var lanDials atomic.Int32
	lanSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		lanDials.Add(1)
		http.Error(w, "no upgrade", http.StatusBadGateway) // a LAN proxy that does not pass Upgrade
	}))
	t.Cleanup(lanSrv.Close)
	sum := sha256.Sum256(lanSrv.Certificate().Raw)
	ep := Endpoint{URL: "wss" + strings.TrimPrefix(lanSrv.URL, "https") + "/v1/nodes/connect", CertSHA256: hex.EncodeToString(sum[:])}
	pub := newHub(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var welcomed atomic.Int32
	go func() { // the public hub: welcome every connection (advertising the LAN endpoint) and answer its close
		for {
			select {
			case <-ctx.Done():
				return
			case c := <-pub.conns:
				go func() {
					if _, _, err := c.Read(ctx); err != nil { // hello
						return
					}
					write(t, c, map[string]any{"type": "welcome", "hub": "pub-hub", "heartbeatSec": 30, "node": "box",
						"lan": []map[string]string{{"url": ep.URL, "certSha256": ep.CertSHA256}}})
					welcomed.Add(1)
					for {
						if _, _, err := c.Read(ctx); err != nil {
							return
						}
					}
				}()
			}
		}
	}()
	const every = 100 * time.Millisecond
	l := &Link{URL: pub.url(), Token: "sk-kinherd-node", Name: "box", AppVersion: "test", Backend: &fakeBackend{}, MaxInFlight: 1,
		LAN: []Endpoint{ep}, FailbackEvery: every}
	go l.Run(ctx)
	// after a few failed failbacks the interval has doubled several times (100 -> 200 -> 400 -> 800 ms)
	deadline := time.Now().Add(8 * time.Second)
	for {
		l.mu.Lock()
		wait := l.failbackWait
		l.mu.Unlock()
		if wait >= 8*every {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("failback interval still %v after %d public connections and %d refused LAN dials: no back-off", wait, welcomed.Load(), lanDials.Load())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if n := welcomed.Load(); n < 4 {
		t.Fatalf("only %d public connections: the doubling must come from failed failbacks", n)
	}
}
