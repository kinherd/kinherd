// SPDX-License-Identifier: Apache-2.0

package sealing

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"slices"
	"sync"

	"kinherd.dev/hub/server/internal/credits"
)

// Batch runs several inputs on one model with one list of job keys. What one run learns counts for all of them: the list
// it fetched again, and the devices that refused.
type Batch struct {
	c                 *Client
	model             string
	smallest, largest int

	mu   sync.Mutex                          // for the two below; a run that ends does not wait for turn
	left map[credits.SizeClass]credits.Micro // how many runs have no answer yet; nil: a single run, which the hub checks itself
	has  *credits.Micro                      // what the account can spend on them, nil until a list names a price

	turn    chan struct{}   // held to use the fields below, also while the list is fetched: the other runs wait for it
	keys    []KeyEntry      // only nodes on which the account can pay all runs that are left
	list    int             // the number of the list in keys, from 1
	stale   bool            // the hub may have told newer prices than those in keys: fetch before the next run
	short   *KeysError      // why no run is sent any more: the account cannot pay all that are left on any node
	refused map[string]bool // the kids that are not asked any more
	again   map[string]int  // the kids that got a second try, and the number of the list that gave it
	last    *Answer         // the last refusal: the answer when no device is left
}

// Batch fetches the job keys for runs on model, one for each of these envelope sizes (RequestSize). When the account's
// credits do not cover all of them on any node, it is refused here, before the first one is sent and paid.
func (c *Client) Batch(ctx context.Context, model string, sizes ...int) (*Batch, error) {
	b := &Batch{c: c, model: model, turn: make(chan struct{}, 1), refused: map[string]bool{}, again: map[string]int{}}
	if len(sizes) > 0 {
		b.smallest, b.largest = slices.Min(sizes), slices.Max(sizes)
	}
	if len(sizes) > 1 {
		b.left = map[credits.SizeClass]credits.Micro{}
		for _, n := range sizes {
			b.left[credits.ClassOf(n)]++
		}
	}
	if err := b.renew(ctx); err != nil {
		return nil, err
	}
	if b.short != nil {
		return nil, b.short
	}
	return b, nil
}

// renew fetches the list and keeps the nodes on which the runs that are left cost no more together than the account has.
// Nothing is held for them: what another program spends meanwhile can still end the batch in its middle.
func (b *Batch) renew(ctx context.Context) error {
	b.stale = true
	keys, err := b.fetch(ctx)
	if err != nil {
		return err
	}
	if b.left != nil && slices.ContainsFunc(keys, costs) {
		if b.has == nil { // all runs so far were free
			has, err := b.available(ctx)
			if err != nil {
				return err
			}
			b.mu.Lock()
			b.has = has
			b.mu.Unlock()
		}
		keys = b.payable(b.eligible(keys))
	}
	b.keys, b.list, b.stale = keys, b.list+1, false
	return nil
}

func costs(k KeyEntry) bool { return len(k.Price.Credits) > 0 }

// payable is keys without the nodes on which the account cannot pay all runs that are left. Without any other it sets short.
func (b *Batch) payable(keys []KeyEntry) []KeyEntry {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []KeyEntry
	least := credits.Micro(math.MaxInt64)
	for _, k := range keys {
		var total credits.Micro
		for class, n := range b.left {
			p, _ := credits.Parse(k.Price.Credits[string(class)].String())
			total += n * p
		}
		if !costs(k) || total <= max(*b.has, 0) {
			out = append(out, k)
		} else {
			least = min(least, total)
		}
	}
	if len(out) == 0 && len(keys) > 0 {
		var n credits.Micro
		for _, m := range b.left {
			n += m
		}
		body, _ := json.Marshal(map[string]any{"error": map[string]string{"code": "insufficient_credits", "message": fmt.Sprintf(
			"%d requests to %s cost %s credits together on the cheapest shared device and you have %s available; your own devices run %[2]s for free",
			n, b.model, least, *b.has)}})
		b.short = &KeysError{Status: http.StatusPaymentRequired, Body: body}
	}
	return out
}

// done takes in that a run of an envelope of size bytes got the answer a.
func (b *Batch) done(size int, a *Answer) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if class := credits.ClassOf(size); a.Status == http.StatusOK && b.left[class] > 0 {
		b.left[class]--
	}
	if charged, _ := a.Meta["charged"].(float64); b.has != nil {
		*b.has -= credits.FromFloat(charged)
	}
}

// eligible is the part of keys that trusted chooses from: when a node is pinned, only the pinned ones. So a pinned node that
// is left out for its price does not open the way to one this client has never seen.
func (b *Batch) eligible(keys []KeyEntry) []KeyEntry {
	b.c.mu.Lock()
	defer b.c.mu.Unlock()
	var pinned []KeyEntry
	for i := range keys {
		if b.c.pinFor(&keys[i]) != "" {
			pinned = append(pinned, keys[i])
		}
	}
	if pinned == nil {
		return keys
	}
	return pinned
}

// available is what the key's account can spend now, without a limit when the hub does not tell this key.
func (b *Batch) available(ctx context.Context) (*credits.Micro, error) {
	unlimited := credits.Micro(math.MaxInt64)
	res, body, err := b.c.do(ctx, http.MethodGet, "/v1/credits", "", nil)
	if err != nil {
		return nil, err
	}
	if res.StatusCode == http.StatusForbidden || res.StatusCode == http.StatusNotFound {
		return &unlimited, nil
	}
	if res.StatusCode != http.StatusOK {
		return nil, &KeysError{res.StatusCode, res.Header.Get("Retry-After"), body}
	}
	var out struct {
		Available *credits.Micro `json:"available"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("GET /v1/credits: %w", err)
	}
	if out.Available == nil {
		return &unlimited, nil
	}
	return out.Available, nil
}

// fetch asks the hub for the keys of the nodes that may run every body of the batch. A node can be too dear for a small
// request and not for a large one, where the highest price is the same for all, and the other way round. So the hub is
// asked for both, if they are of two size classes and a node costs something. The second list is the newer one and the
// one whose order tells the prices apart.
func (b *Batch) fetch(ctx context.Context) ([]KeyEntry, error) {
	keys, err := b.c.KeysFor(ctx, b.model, b.largest)
	if err != nil || credits.ClassOf(b.smallest) == credits.ClassOf(b.largest) ||
		!slices.ContainsFunc(keys, costs) {
		return keys, err
	}
	both, err := b.c.KeysFor(ctx, b.model, b.smallest)
	return slices.DeleteFunc(both, func(k KeyEntry) bool {
		return !slices.ContainsFunc(keys, func(l KeyEntry) bool { return l.Node == k.Node })
	}), err
}

// Run is Client.Run for one input. Many goroutines may call it at once; those that find no device left share one answer.
func (b *Batch) Run(ctx context.Context, contentType string, body []byte) (*Answer, error) {
	for renewed := false; ; {
		k, list, last, err := b.next(ctx)
		if k == nil {
			return last, err
		}
		a, err := b.c.send(ctx, k, b.model, contentType, body)
		if err != nil {
			return nil, err
		}
		if a.Body != nil {
			b.done(RequestSize(contentType, len(body)), a)
			return a, nil
		}
		switch a.Code() {
		case "job_key_unknown":
			err = b.unknown(ctx, k.JobKey.KID, list, a, !renewed)
			renewed = true
		case "unsupported_media_type":
			err = b.refuse(ctx, k.JobKey.KID, a)
		default:
			return a, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

func (b *Batch) lock(ctx context.Context) error {
	select {
	case b.turn <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *Batch) unlock() { <-b.turn }

// next is the key to seal to, with the number of its list. Without one it is the last refusal, which says why, or an error.
func (b *Batch) next(ctx context.Context) (*KeyEntry, int, *Answer, error) {
	if err := b.lock(ctx); err != nil {
		return nil, 0, nil, err
	}
	defer b.unlock()
	if b.stale {
		if err := b.renew(ctx); err != nil {
			return nil, 0, nil, err
		}
	}
	if b.short != nil {
		return nil, 0, nil, b.short
	}
	k, err := b.c.trusted(b.keys, b.refused)
	if err != nil && b.last != nil {
		return nil, 0, b.last, nil
	}
	return k, b.list, nil, err
}

func (b *Batch) refuse(ctx context.Context, kid string, a *Answer) error {
	if err := b.lock(ctx); err != nil {
		return err
	}
	defer b.unlock()
	b.refused[kid], b.last = true, a
	return nil
}

// unknown takes in that the hub did not know kid of list number list, or had not told this key what it costs now. With
// fetch it gets a new list, unless another run already did. A device that the new list names with a price in credits gets a
// second try, once: the hub has told the price now. Any other one stays out.
func (b *Batch) unknown(ctx context.Context, kid string, list int, a *Answer, fetch bool) error {
	if err := b.lock(ctx); err != nil {
		return err
	}
	defer b.unlock()
	if fetch && list == b.list {
		if err := b.renew(ctx); err != nil {
			return err
		}
	}
	b.last = a
	switch {
	case list < b.again[kid]: // sent before the second try
	case list < b.list && b.again[kid] == 0 && b.priced(kid):
		b.again[kid] = b.list
		delete(b.refused, kid)
	default:
		b.refused[kid] = true
	}
	return nil
}

// priced reports whether the list names kid with a price in credits.
func (b *Batch) priced(kid string) bool {
	for i := range b.keys {
		if b.keys[i].JobKey.KID == kid {
			return costs(b.keys[i])
		}
	}
	return false
}
