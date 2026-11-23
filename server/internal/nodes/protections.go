// SPDX-License-Identifier: Apache-2.0

package nodes

import (
	"math"

	"kinherd.dev/hub/server/internal/protocol"
)

// sanitizeProtections bounds what a node reports (it is shown on the dashboard and decides market eligibility).
func sanitizeProtections(p *protocol.Protections) *protocol.Protections {
	if p == nil {
		return nil
	}
	c := *p
	clamp := func(v, lo, hi float64) float64 {
		if math.IsNaN(v) || v < lo {
			return lo
		}
		return math.Min(v, hi)
	}
	c.IdleMinutes = clamp(c.IdleMinutes, 0, 24*60)
	c.MaxTempC = clamp(c.MaxTempC, 0, 200)
	c.MaxThermal = trunc(c.MaxThermal, 24)
	c.Reason = trunc(c.Reason, 200)
	return &c
}

// setProtections replaces a node's reported protections (from a heartbeat). Resuming wakes requests waiting for a
// node, like a node that connects.
func (m *Manager) setProtections(n *Node, p *protocol.Protections) {
	m.mu.Lock()
	resumed := paused(n.protect) && !paused(p)
	n.protect = p
	if resumed {
		m.signal()
	}
	m.mu.Unlock()
}

func copyProtections(p *protocol.Protections) *protocol.Protections {
	if p == nil {
		return nil
	}
	c := *p
	return &c
}
