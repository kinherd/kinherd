// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"fmt"
	"maps"
	"sync"
)

// spareMB is what a start leaves free beside the model.
const spareMB = 256

// Memory is what the chat models of one node share: each holds its MemoryMB from before its start until its llama-server
// has ended, so that models which start together do not count on the same memory.
type Memory struct {
	Now   func() (freeMB, totalMB int) // this machine's (0: not known)
	First []*Server                    // config.json's models: not checked, so a package's leaves them their memory

	mu   sync.Mutex
	held map[*Server]bool
}

// take holds the memory of s, or says why it does not fit. Only a package's model is checked.
func (m *Memory) take(s *Server) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.held == nil {
		m.held = map[*Server]bool{}
	}
	if s.Package {
		if free, known := m.freeLocked(); known && free < s.MemoryMB+spareMB {
			return fmt.Errorf("not enough memory: the model needs %d MB plus %d MB to spare, %d MB is free", s.MemoryMB, spareMB, free)
		}
	}
	m.held[s] = true
	return nil
}

func (m *Memory) giveBack(s *Server) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.held, s)
}

// freeLocked is what no other model needs: a loaded one's file can count as free (its pages are a cache), and one that
// still starts, or is about to, has not taken its memory yet.
func (m *Memory) freeLocked() (int, bool) {
	free, total := m.Now()
	if free <= 0 || total <= 0 {
		return free, free > 0
	}
	needs := maps.Clone(m.held)
	for _, o := range m.First {
		if o.URL == "" && o.Active() && !o.Broken() {
			needs[o] = true
		}
	}
	for o := range needs {
		total -= o.MemoryMB
		if !o.Ready() {
			free -= o.MemoryMB
		}
	}
	return max(0, min(free, total)), true
}
