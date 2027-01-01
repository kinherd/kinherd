// SPDX-License-Identifier: Apache-2.0

package server

import (
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

// How fast a device answers a model: what the hub measured, else the registry's benchmarks.

type registryEntry struct {
	results []store.Result
	exp     time.Time
}

// registryP50 is the newest benchmark p50 of model on a device like dev ("works" or "tweaks"), 0 when none.
func (s *Server) registryP50(model string, dev protocol.Device) float64 {
	p, _ := s.registryOf(model, dev)
	return p
}

// registryOf is the registry's latest benchmark of model on this device (manufacturer and model): its p50 (0 when
// none) and the backend it ran on ("" when none).
func (s *Server) registryOf(model string, dev protocol.Device) (float64, string) {
	now := time.Now()
	s.mcache.mu.Lock()
	e, ok := s.mcache.registry[model]
	s.mcache.mu.Unlock()
	if !ok || now.After(e.exp) {
		res, _ := s.st.Results(store.Filter{Model: model, Latest: true, Limit: 2000})
		e = registryEntry{res, now.Add(time.Minute)}
		s.mcache.mu.Lock()
		if s.mcache.registry == nil {
			s.mcache.registry = map[string]registryEntry{}
		}
		s.mcache.registry[model] = e
		s.mcache.mu.Unlock()
	}
	p50, backend := 0.0, ""
	for _, r := range e.results {
		if r.Status == "fails" || !strings.EqualFold(r.Device.Manufacturer, dev.Manufacturer) || !strings.EqualFold(r.Device.Model, dev.Model) {
			continue
		}
		if r.P50MS != nil && p50 == 0 {
			p50 = *r.P50MS
			if r.Backend != "" {
				backend = r.Backend // the backend of the result whose latency is used
			}
		}
		if backend == "" {
			backend = r.Backend
		}
	}
	return p50, backend
}

// latencyOf is the best p50 estimate for model on a node: live EWMA, else the registry, else 0.
func (s *Server) latencyOf(model string, live float64, dev protocol.Device) (float64, string) {
	if live > 0 {
		return live, "live"
	}
	if p := s.registryP50(model, dev); p > 0 {
		return p, "registry"
	}
	return 0, "default"
}
