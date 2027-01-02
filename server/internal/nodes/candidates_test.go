// SPDX-License-Identifier: Apache-2.0

package nodes

import (
	"log/slog"
	"strings"
	"sync"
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

// refusals keeps the log lines about refused nodes (sessions of earlier tests may still log their end).
type refusals struct {
	mu    sync.Mutex
	lines []string
}

func (r *refusals) Write(b []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if strings.Contains(string(b), "node refused") {
		r.lines = append(r.lines, string(b))
	}
	return len(b), nil
}

// The operator reads in the log why a node stays away: the hub holds as many as nodes.maxNodes allows.
func TestNodeCapIsLogged(t *testing.T) {
	log, old := &refusals{}, slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(log, nil)))
	defer slog.SetDefault(old)
	m := NewManager(Config{HubName: "hub", MaxNodes: 1})
	attachAnswer(t, m, "a", "loaded", 200, 0)
	attachAnswer(t, m, "a", "loaded", 200, 0) // the same node again is not one more
	if _, _, err := m.attach(&Node{Name: "b", Source: SourceWebSocket, t: &answerT{}}, nil); err == nil {
		t.Fatal("a second node attached")
	}
	log.mu.Lock()
	defer log.mu.Unlock()
	if len(log.lines) != 1 || !strings.Contains(log.lines[0], "node=b maxNodes=1") {
		t.Errorf("log: %q", log.lines)
	}
}

// A device that serves again brings a new list with the same heartbeat: no request may find it by a model that it listed
// only while it waited. The clock is read while the heartbeat is taken in, so it looks at every step under the lock.
func TestHeartbeatChangesServingAndModelsAtOnce(t *testing.T) {
	m := NewManager(Config{HubName: "hub"})
	n := &Node{Name: "pc", Source: SourceWebSocket, t: &answerT{}}
	if _, _, err := m.attach(n, nil); err != nil {
		t.Fatal(err)
	}
	now, looking, found := time.Now(), false, false
	m.SetClock(func() time.Time {
		if !looking {
			looking = true
			found = found || len(m.candidatesLocked("talk")) > 0
			looking = false
		}
		return now
	})
	m.handleFrame(n, nil, []byte(`{"type":"heartbeat","protections":{"serving":false,"reason":"user active"},"models":[{"id":"see","state":"loaded"},{"id":"talk","state":"unloaded"}]}`))
	m.handleFrame(n, nil, []byte(`{"type":"heartbeat","protections":{"serving":true},"models":[{"id":"see","state":"loaded"}]}`))
	if found || !m.Has("see") || m.Has("talk") {
		t.Errorf("found by a model from before: %v; see %v, talk %v", found, m.Has("see"), m.Has("talk"))
	}
}
