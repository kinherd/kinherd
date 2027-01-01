// SPDX-License-Identifier: Apache-2.0

package nodes

import (
	"testing"
	"time"
)

func TestRemoteIP(t *testing.T) {
	m := NewManager(Config{HubName: "hub"})
	n := &Node{Name: "tv", Source: SourceWebSocket, RemoteIP: "203.0.113.7", t: &answerT{}}
	if _, _, err := m.attach(n, nil); err != nil {
		t.Fatal(err)
	}
	if ip, none := m.RemoteIP("tv"), m.RemoteIP("other"); ip != "203.0.113.7" || none != "" {
		t.Fatalf("%q, of an unknown node %q", ip, none)
	}
}

// A node that answered 500 gets its place back with its first good answer, not only when failedFor is over.
func TestServedRunEndsFailure(t *testing.T) {
	now := time.Now()
	m := NewManager(Config{HubName: "hub"})
	m.SetClock(func() time.Time { return now })
	x := attachAnswer(t, m, "a", "loaded", 500, 1)
	runN(m, 1)
	x.status.Store(200)
	runN(m, 1) // alone, so it is asked although it failed
	attachAnswer(t, m, "b", "loaded", 200, 1e6)
	if c := m.Candidates("m"); len(c) != 2 || c[0].Name != "a" {
		t.Fatalf("still last after a good answer: %+v", c)
	}
}
