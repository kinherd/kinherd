// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/guest"
	"kinherd.dev/hub/node-linux/internal/hub"
	"kinherd.dev/hub/node-linux/internal/runtime"
)

// linkHub is a hub's node link: it welcomes every node with a token it knows, and keeps what the node sends.
type linkHub struct {
	*httptest.Server
	t      *testing.T
	frames chan map[string]any
	conns  chan *websocket.Conn
	files  map[string][]byte // packages

	mu    sync.Mutex
	token string
	dials []string // the token of each dial
	gets  []string // other requests
}

func newLinkHub(t *testing.T, tls bool) *linkHub {
	h := &linkHub{t: t, token: "sk-node", frames: make(chan map[string]any, 1000), conns: make(chan *websocket.Conn, 10)}
	f := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		h.mu.Lock()
		ok := token == h.token
		if strings.HasSuffix(r.URL.Path, "/connect") {
			h.dials = append(h.dials, token)
		} else {
			h.gets = append(h.gets, r.URL.Path)
		}
		h.mu.Unlock()
		if !ok {
			http.Error(w, `{"error":{"code":"unauthorized"}}`, 401)
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/connect") {
			if b := h.files[path.Base(r.URL.Path)]; b != nil {
				_, _ = w.Write(b)
				return
			}
			http.NotFound(w, r)
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		c.SetReadLimit(1 << 20)
		for first := true; ; first = false {
			_, b, err := c.Read(r.Context())
			if err != nil {
				return
			}
			var m map[string]any
			_ = json.Unmarshal(b, &m)
			h.frames <- m
			if first {
				h.send(c, `{"type":"welcome","hub":"hub","heartbeatSec":30,"node":"box","maxInFlight":1}`)
				h.conns <- c
			}
		}
	})
	if tls {
		h.Server = httptest.NewTLSServer(f)
	} else {
		h.Server = httptest.NewServer(f)
	}
	t.Cleanup(h.Close)
	return h
}

func (h *linkHub) send(c *websocket.Conn, frame string) {
	if err := c.Write(context.Background(), websocket.MessageText, []byte(frame)); err != nil {
		h.t.Errorf("hub: %v", err)
	}
}

// next is the node's next frame that ok accepts.
func (h *linkHub) next(what string, ok func(map[string]any) bool) map[string]any {
	h.t.Helper()
	late := time.After(10 * time.Second)
	for {
		select {
		case m := <-h.frames:
			if ok(m) {
				return m
			}
		case <-late:
			h.t.Fatalf("no %s from the node", what)
		}
	}
}

func noModels(m map[string]any) bool {
	models, _ := m["models"].([]any)
	return m["type"] == "heartbeat" && len(models) == 0
}

// servingNode is twoKeyNode with a policy that always serves, paired with h and its pairing on disk.
func servingNode(t *testing.T, h *linkHub) *Node {
	t.Helper()
	t.Setenv("AIGW_MDNS", "off")
	t.Setenv("AIGW_SEALING", "off")
	n, p, creds := twoKeyNode(t)
	creds.WSURL = "ws" + strings.TrimPrefix(h.URL, "http") + "/v1/nodes/connect"
	creds.Pin.Link = hub.Origin(creds.WSURL)
	n.Settings.Policy = guest.Policy{MaxOtherCPUPercent: 1e6, CheckSeconds: 0.5}
	if err := config.SaveCredentials(p, creds); err != nil {
		t.Fatal(err)
	}
	return n
}

// serve runs n until the test ends; the channel gets what Serve returned.
func serve(t *testing.T, n *Node) (stop func(), ended <-chan error) {
	ctx, cancel := context.WithCancel(context.Background())
	done, c := make(chan struct{}), make(chan error, 1)
	go func() {
		defer close(done)
		c <- n.Serve(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Error("the node does not stop")
		}
	})
	return cancel, c
}

func wait(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 1000 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out: %s", what)
}

// blockedRun makes runs of a model wait until release is closed; started gets one entry per run.
func blockedRun(t *testing.T) (started chan struct{}, release chan struct{}) {
	fakeModels(t)
	started, release = make(chan struct{}, 10), make(chan struct{})
	run := runModel
	runModel = func(m *runtime.Model, ctx context.Context, b []byte) (*runtime.Result, error) {
		started <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return run(m, ctx, b)
	}
	return started, release
}

func job(id string) string {
	return `{"type":"run","id":"` + id + `","model":"pkg-c","contentType":"image/jpeg","bodyB64":"` + base64.StdEncoding.EncodeToString([]byte{1}) + `"}`
}

// A node that is told to stop says so, and ends when its running job has answered.
func TestStopLetsTheJobFinish(t *testing.T) {
	h := newLinkHub(t, false)
	n := servingNode(t, h)
	started, release := blockedRun(t)
	stop, ended := serve(t, n)
	c := <-h.conns
	h.send(c, job("j1"))
	<-started
	stop()
	h.next("empty model list", noModels)
	select {
	case err := <-ended:
		t.Fatalf("stopped with a running job: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	if m := h.next("result", func(m map[string]any) bool { return m["id"] == "j1" }); m["status"] != 200.0 {
		t.Errorf("result %v", m)
	}
	if err := <-ended; err != nil {
		t.Error(err)
	}
	var st Status
	b, _ := os.ReadFile(filepath.Join(n.Paths.State, "status.json"))
	if json.Unmarshal(b, &st) != nil || st.Link.State != hub.StateStopped || st.Link.Served != 1 {
		t.Errorf("status.json %s", b)
	}
}

// Hurry ends the wait; without a job there is none.
func TestStopInAHurry(t *testing.T) {
	h := newLinkHub(t, false)
	n := servingNode(t, h)
	hurry := make(chan struct{})
	n.Hurry = hurry
	started, _ := blockedRun(t)
	stop, ended := serve(t, n)
	c := <-h.conns
	h.send(c, job("j1"))
	<-started
	stop()
	h.next("empty model list", noModels)
	close(hurry)
	select {
	case <-ended:
	case <-time.After(8 * time.Second):
		t.Fatal("still waiting for the job")
	}
}
