// SPDX-License-Identifier: Apache-2.0

package server

import (
	"fmt"
	"maps"
	"time"

	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/store"
)

// What other accounts' devices ask in credits mode, and what a key was told they ask (docs/CREDITS.md, "Who sets the
// price" and "What a key was told holds").

// pricesOf is what the device of listing l asks: its owner's price for a small request, moved into the hub's bounds, or
// the suggested price of the table when the owner set none.
func (s *Server) pricesOf(t credits.PriceTable, l store.Listing) credits.Prices {
	small, priced := t.Price(l.Model, credits.SizeS)
	if l.Price > 0 && priced {
		lo, hi := s.priceBounds(t, l.Model)
		small = min(max(l.Price, lo), hi)
	}
	return t.PricesAt(small)
}

// priceBounds are the lowest and the highest price an owner may ask for a small request of model.
func (s *Server) priceBounds(t credits.PriceTable, model string) (lo, hi credits.Micro) {
	l, h := s.cfg.Market.Limits(model)
	lo, hi = credits.FromFloat(l), credits.FromFloat(h)
	if t.Max > 0 {
		hi = min(hi, t.Max)
	}
	return min(lo, hi), hi
}

// limit is the most the buyer pays for a request of class c on model: what its key or its program allow, or the suggested
// price, so a program that knows nothing of owners' prices never meets a dearer device.
func (b buyer) limit(t credits.PriceTable, model string, c credits.SizeClass) credits.Micro {
	if b.maxPrice != nil {
		return *b.maxPrice
	}
	p, _ := t.Price(model, c)
	return p
}

// limitWords names limit in a refusal: what the price is above.
func (b buyer) limitWords(limit credits.Micro) string {
	if b.maxPrice != nil {
		return fmt.Sprintf("your limit of %s", limit)
	}
	return fmt.Sprintf("the suggested price of %s; to allow more, set a limit for this key", limit)
}

// A key that GET /v1/sealing/keys told a device's prices pays at most these for shownFor, whatever happens to the price
// meanwhile, and a device it was told is free is not for sale to it for as long, nor after that until a list names its
// price. The memory is the hub's own: after a restart, or when it was emptied at shownMax, a sealed run is refused until
// the key has fetched the keys again. Two programs that share a key are safe as long as the hub remembers; after that only
// the key's limit protects the one that still holds the older list.
const (
	shownFor = 15 * time.Minute // longer than any client uses one list (kinherd proxy: 10 minutes)
	shownMax = 100_000
)

type shownKey struct {
	key, node int64 // the ids of the client key and of the node's key
	model     string
}

type shownPrices struct {
	now, low  credits.Prices // told last; the lowest told shortly before that
	at, until time.Time      // when now was told; low counts until
	free      time.Time      // told as free: not for sale until
}

// noteShownPrice remembers that the key was just told o's prices for model, or that o is free.
func (s *Server) noteShownPrice(key int64, model string, o offer, now time.Time) {
	m := &s.mcache
	m.mu.Lock()
	defer m.mu.Unlock()
	k := shownKey{key, o.keyID, model}
	e, known := m.shown[k]
	if o.tier != tierPriced {
		e = shownPrices{free: now.Add(shownFor)} // a price told earlier is not what this list says
	} else {
		if fresh := e.at.Add(shownFor); now.Before(fresh) && !maps.Equal(e.now, o.prices) {
			low := maps.Clone(e.now)
			if now.Before(e.until) {
				for c, p := range e.low {
					low[c] = min(low[c], p)
				}
			}
			e.low, e.until = low, fresh
		}
		e.now, e.at = o.prices, now
	}
	if !known && len(m.shown) >= shownMax {
		maps.DeleteFunc(m.shown, func(_ shownKey, e shownPrices) bool { // until is never later than at + shownFor
			return !now.Before(e.at.Add(shownFor)) && !now.Before(e.free)
		})
		if len(m.shown) > shownMax/2 { // else a full map would be searched again for every new entry
			m.shown = nil
		}
	}
	if m.shown == nil {
		m.shown = map[shownKey]shownPrices{}
	}
	m.shown[k] = e
}

// toldFree reports whether the key was told lately that o is free.
func (s *Server) toldFree(key int64, model string, o offer, now time.Time) bool {
	s.mcache.mu.Lock()
	defer s.mcache.mu.Unlock()
	return now.Before(s.mcache.shown[shownKey{key, o.keyID, model}].free)
}

// agreedPrices is what a sealed run of the key on o costs: o's prices, each at most what the key was told. It reports
// false when the key was not told what size class c costs now: it must fetch the keys first.
func (s *Server) agreedPrices(key int64, model string, o offer, c credits.SizeClass, now time.Time) (credits.Prices, bool) {
	s.mcache.mu.Lock()
	defer s.mcache.mu.Unlock()
	e := s.mcache.shown[shownKey{key, o.keyID, model}]
	if e.now == nil || now.Before(e.free) {
		return o.prices, false
	}
	if !now.Before(e.at.Add(shownFor)) {
		return o.prices, o.prices[c] <= e.now[c]
	}
	out := credits.Prices{}
	for c, p := range o.prices {
		out[c] = min(p, e.now[c])
		if now.Before(e.until) {
			out[c] = min(out[c], e.low[c])
		}
	}
	return out, true
}
