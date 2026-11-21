// SPDX-License-Identifier: Apache-2.0

package hub

import (
	"testing"
	"time"
)

func TestFailbackBacksOff(t *testing.T) {
	l := &Link{FailbackEvery: 2 * time.Minute, LAN: []Endpoint{{URL: "wss://192.168.50.20:8443/v1/nodes/connect"}}}
	want := []time.Duration{2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, FailbackMax, FailbackMax}
	if got := l.nextFailback(false); got != want[0] {
		t.Fatalf("first %v", got)
	}
	for i := 1; i < len(want); i++ {
		if got := l.nextFailback(true); got != want[i] {
			t.Fatalf("round %d: %v want %v", i, got, want[i])
		}
	}
	if got := l.nextFailback(false); got != FailbackMax {
		t.Fatalf("untried round changed the interval: %v", got)
	}
	l.mu.Lock()
	l.LAN = []Endpoint{{URL: "wss://192.168.20.20:8443/v1/nodes/connect"}}
	l.mu.Unlock()
	if got := l.nextFailback(true); got != 2*time.Minute {
		t.Fatalf("new LAN list: %v", got)
	}
	l.resetFailback()
	if got := l.nextFailback(false); got != 2*time.Minute {
		t.Fatalf("after a switch: %v", got)
	}
}
