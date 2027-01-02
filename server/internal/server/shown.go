// SPDX-License-Identifier: Apache-2.0

package server

import (
	"fmt"
	"maps"
	"slices"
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

// offered reports whether l is on the market.
func offered(l store.Listing) bool { return l.Enabled && l.Visibility == store.VisibilityMarket }

// leftover reports whether the price of l, which is not on offer, gives way to the suggested one when l goes on the market:
// an owner could not set it now, because it is too low or has more than two digits that count. A hub without credits stored
// such numbers, and nobody was ever charged them; the lowest allowed price would give the device away. One above the
// highest price stays, and the highest applies.
func (s *Server) leftover(t credits.PriceTable, l store.Listing) bool {
	suggested, priced := t.Price(l.Model, credits.SizeS)
	lo, _ := s.priceBounds(t, l.Model)
	return priced && l.Price > 0 && l.Price != suggested && (l.Price < lo || !l.Price.TwoDigits())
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
	told []toldPrices // oldest first, each once; the last one stays when its time is over
	free time.Time    // told as free: not for sale until
}

// toldPrices are what one list said, and how long it holds.
type toldPrices struct {
	prices, suggested credits.Prices // of the device, and of the table then
	until             time.Time
}

// noteShownPrice remembers that the key was just told o's prices for model, or that o is free. An own device takes no place
// in the memory: it is not for sale to its owner's keys.
func (s *Server) noteShownPrice(key int64, model string, o offer, now time.Time) {
	m := &s.mcache
	m.mu.Lock()
	defer m.mu.Unlock()
	k := shownKey{key, o.keyID, model}
	if o.tier == tierOwn {
		delete(m.shown, k)
		return
	}
	e, known := m.shown[k]
	if o.tier != tierPriced {
		e = shownPrices{free: now.Add(shownFor)} // a price told earlier is not what this list says
	} else {
		e.told = slices.DeleteFunc(e.told, func(p toldPrices) bool {
			return !now.Before(p.until) || maps.Equal(p.prices, o.prices) && maps.Equal(p.suggested, o.suggested)
		})
		e.told = append(e.told, toldPrices{o.prices, o.suggested, now.Add(shownFor)})
	}
	if !known && len(m.shown) >= shownMax {
		maps.DeleteFunc(m.shown, func(_ shownKey, e shownPrices) bool {
			return !now.Before(e.free) && (len(e.told) == 0 || !now.Before(e.told[len(e.told)-1].until))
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

// forgetShown drops what these keys were told: they are revoked or switched off. A list that is being made for one at this
// moment may still note its prices; those go when the memory is cleaned.
func (s *Server) forgetShown(keys ...int64) {
	s.mcache.mu.Lock()
	defer s.mcache.mu.Unlock()
	maps.DeleteFunc(s.mcache.shown, func(k shownKey, _ shownPrices) bool { return slices.Contains(keys, k.key) })
}

// toldFree reports whether the key was told lately that o is free.
func (s *Server) toldFree(key int64, model string, o offer, now time.Time) bool {
	s.mcache.mu.Lock()
	defer s.mcache.mu.Unlock()
	return now.Before(s.mcache.shown[shownKey{key, o.keyID, model}].free)
}

// agreedPrices is what a sealed run of the key on o costs: o's prices, each at most what the key was told. It reports
// false when the key was not told what size class c costs now: it must fetch the keys first. suggested are o's suggested
// prices, each at least what was suggested when the key was told: a lower table does not refuse what it was told under another.
func (s *Server) agreedPrices(key int64, model string, o offer, c credits.SizeClass, now time.Time) (agreed, suggested credits.Prices, told bool) {
	s.mcache.mu.Lock()
	defer s.mcache.mu.Unlock()
	e := s.mcache.shown[shownKey{key, o.keyID, model}]
	if len(e.told) == 0 || now.Before(e.free) {
		return o.prices, o.suggested, false
	}
	if last := e.told[len(e.told)-1]; !now.Before(last.until) {
		return o.prices, o.suggested, o.prices[c] <= last.prices[c]
	}
	agreed, suggested = maps.Clone(o.prices), maps.Clone(o.suggested)
	for _, p := range e.told {
		if now.Before(p.until) {
			for c := range agreed {
				agreed[c] = min(agreed[c], p.prices[c])
			}
			for c := range suggested {
				suggested[c] = max(suggested[c], p.suggested[c])
			}
		}
	}
	return agreed, suggested, true
}
