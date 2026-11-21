// SPDX-License-Identifier: Apache-2.0

package hub

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestHelloAndHeartbeatCarryProtections(t *testing.T) {
	h := newHub(t)
	be := &fakeBackend{}
	serving := true
	l := &Link{URL: h.url(), Token: "sk-kinherd-node", Name: "box", AppVersion: "test", Backend: be,
		Protections: func() *Protections {
			return &Protections{RequireCharging: true, RequireIdle: true, IdleMinutes: 10, MaxTempC: 90, AllowMetered: true, Serving: serving}
		}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go l.Run(ctx)
	c := <-h.conns
	hello := readJSON(t, c)
	p, _ := hello["protections"].(map[string]any)
	if p == nil || p["requireCharging"] != true || p["idleMinutes"].(float64) != 10 || p["maxTempC"].(float64) != 90 || p["serving"] != true {
		t.Fatalf("hello protections = %v", hello["protections"])
	}
	write(t, c, map[string]any{"type": "welcome", "hub": "h", "heartbeatSec": 30})
	waitState(t, l, func(s LinkStatus) bool { return s.State == StateConnected }, "connected")
	l.Nudge()
	for {
		m := readRaw(t, c)
		if m["type"] == "heartbeat" {
			if hp, _ := m["protections"].(map[string]any); hp == nil || hp["requireIdle"] != true {
				t.Fatalf("heartbeat protections = %v", m["protections"])
			}
			return
		}
	}
}

// readRaw is readJSON without skipping heartbeats.
func readRaw(t *testing.T, c *websocket.Conn) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, b, err := c.Read(ctx)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var m map[string]any
	json.Unmarshal(b, &m)
	return m
}
