// SPDX-License-Identifier: Apache-2.0

package nodes

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/coder/websocket"

	"kinherd.dev/hub/server/internal/protocol"
)

// A run frame that is still being written to a node (a big body on a slow link) must not hold up the results of
// the node's other runs: the session's read loop never waits for a write.
func TestBigWriteDoesNotBlockResults(t *testing.T) {
	m := NewManager(Config{HubName: "hub", MaxInFlight: 2})
	srv := hub(t, m)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+srv.URL[len("http"):], &websocket.DialOptions{HTTPHeader: map[string][]string{"Authorization": {"Bearer slow"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	c.SetReadLimit(64 << 20)
	send := func(v any) {
		b, _ := json.Marshal(v)
		if err := c.Write(ctx, websocket.MessageText, b); err != nil {
			t.Error(err)
		}
	}
	read := func() protocol.Run {
		var r protocol.Run
		for r.Type != protocol.TypeRun {
			_, data, err := c.Read(ctx)
			if err != nil {
				return protocol.Run{}
			}
			_ = json.Unmarshal(data, &r)
		}
		return r
	}
	send(protocol.Hello{Type: protocol.TypeHello, Name: "slow", Models: []protocol.Model{{ID: "m", Version: "1", Task: "image-classification", State: "loaded"}},
		Protections: &protocol.Protections{RequireCharging: true, RequireIdle: true, IdleMinutes: 10, Serving: true}})
	if _, _, err := c.Read(ctx); err != nil { // welcome
		t.Fatal(err)
	}
	waitFor(t, "node", func() bool { return m.Has("m") })

	aDone := make(chan time.Time, 1)
	go func() {
		if r, err := m.Run(ctx, "m", "image/jpeg", []byte("small")); err != nil || r.Status != 200 {
			t.Errorf("run a: %v %+v", err, r)
		}
		aDone <- time.Now()
	}()
	a := read()
	// The node stops reading: the hub's write of the next, big run frame fills the socket buffers and blocks.
	go func() { _, _ = m.Run(ctx, "m", "image/jpeg", make([]byte, 32<<20)) }()
	time.Sleep(300 * time.Millisecond)
	sent := time.Now()
	send(protocol.Result{Type: protocol.TypeResult, ID: a.ID, Status: 200, Body: json.RawMessage(`{}`)})
	var wait time.Duration
	select {
	case done := <-aDone:
		wait = done.Sub(sent)
	case <-time.After(3 * time.Second):
		wait = -1
	}
	if b := read(); b.ID != "" { // read the big frame at last, so the hub's write ends
		send(protocol.Result{Type: protocol.TypeResult, ID: b.ID, Status: 200, Body: json.RawMessage(`{}`)})
	}
	if wait < 0 {
		t.Fatal("run a's result waited for the other run's frame to be written")
	}
	t.Logf("run a answered %v after its result was sent", wait)
}
