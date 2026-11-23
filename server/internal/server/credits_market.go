// SPDX-License-Identifier: Apache-2.0

package server

// The sealed-only market with fixed prices (docs/CREDITS.md, "Routing"): own devices first, then devices shared
// in trusted groups, both free, then other owners' priced listings on this hub, with a hold reserved atomically
// with dispatch.

// creditsMode reports whether the market runs on the pushed price table (market.enabled and market.priceTable).
func (s *Server) creditsMode() bool { return s.cfg.Market.Enabled && s.cfg.Market.PriceTable }
