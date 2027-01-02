// SPDX-License-Identifier: Apache-2.0

package nodes

import (
	"context"
	"testing"
	"time"
)

// A run frame that is still being written to a node (a big body on a slow link) must not hold up the results of
// the node's other runs: the session's read loop never waits for a write.
func TestBigWriteDoesNotBlockResults(t *testing.T) {
	m := NewManager(Config{HubName: "hub", MaxInFlight: 2})
	n := newSlowNode(t, m)
	a := startRun(context.Background(), m, []byte("small"))
	ra := n.run()
	b := startRun(context.Background(), m, make([]byte, 1<<20)) // the node does not read: the write blocks
	link := m.WSNodes()[0].t.(*wsSession)
	waitFor(t, "the large write", func() bool { return len(link.wmu) == 1 })
	n.answer(ra)
	select {
	case o := <-a:
		if o.err != nil || o.r.Status != 200 {
			t.Errorf("run a: %v %+v", o.err, o.r.Answer)
		}
	case <-time.After(3 * time.Second):
		t.Error("run a's result waited for the other run's frame to be written")
	}
	n.answer(n.run()) // read the big frame at last, so the hub's write ends
	<-b
}
