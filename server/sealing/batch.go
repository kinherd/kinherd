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
	c     *Client
	model string

	mu   sync.Mutex                          // for the three below; a run that ends does not wait for turn
	left map[credits.SizeClass]credits.Micro // how many runs have no answer yet; nil: a single run, which the hub checks itself
	away map[credits.SizeClass]credits.Micro // how many of them are on their way: the hub holds their price already
	has  *credits.Micro                      // what the account can spend on them, nil until a list names a price

	turn    chan struct{}             // held to use the fields below, also while the list is fetched: the other runs wait for it
	size    map[credits.SizeClass]int // the largest envelope of each class
	keys    []KeyEntry                // only nodes on which the account can pay all runs that are left
	classes []credits.SizeClass       // what the hub was asked for when it gave keys
	list    int                       // the number of the list in keys, from 1
	stale   bool                      // the hub may have told newer prices than those in keys: fetch before the next run
	short   *KeysError                // why no run is sent any more: the account cannot pay all that are left on any node
	refused map[string]bool           // the kids that are not asked any more
	again   map[string]int            // the kids that got a second try, and the number of the list that gave it
	last    *Answer                   // the last refusal: the answer when no device is left
}

// Batch fetches the job keys for runs on model, one for each of these envelope sizes (RequestSize). When the account's
// credits do not cover all of them on any node, it is refused here, before the first one is sent and paid.
func (c *Client) Batch(ctx context.Context, model string, sizes ...int) (*Batch, error) {
	b := &Batch{c: c, model: model, turn: make(chan struct{}, 1), away: map[credits.SizeClass]credits.Micro{},
		size: map[credits.SizeClass]int{}, refused: map[string]bool{}, again: map[string]int{}}
	if len(sizes) > 1 {
		b.left = map[credits.SizeClass]credits.Micro{}
	}
	var size int
	for _, size = range sizes {
		class := credits.ClassOf(size)
		b.size[class] = max(b.size[class], size)
		if b.left != nil {
			b.left[class]++
		}
	}
	if err := b.renew(ctx, size); err != nil {
		return nil, err
	}
	if b.short != nil {
		return nil, b.short
	}
	return b, nil
}

// renew fetches the list and keeps the nodes on which the runs that are left cost no more together than the account has.
// Nothing is held for them: what another program spends meanwhile can still end the batch in its middle. size is that of the
// run that needs the list.
func (b *Batch) renew(ctx context.Context, size int) error {
	b.stale = true
	class := credits.ClassOf(size)
	b.size[class] = max(b.size[class], size)
	classes := b.waiting(class)
	keys, err := b.fetch(ctx, b.size[classes[0]], b.size[classes[len(classes)-1]])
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
	b.keys, b.classes, b.list, b.stale = keys, classes, b.list+1, false
	return nil
}

// waiting are the size classes, in order, of the runs that still have to be sent, and class. The hub leaves out each node
// on which the balance does not cover one run of the size it is asked for, so it is not asked for a size that is done.
func (b *Batch) waiting(class credits.SizeClass) []credits.SizeClass {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(credits.SizeClasses), func(c credits.SizeClass) bool {
		return c != class && b.left[c] <= b.away[c]
	})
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

// back takes in that a run of an envelope of size bytes is no longer on its way: it got the answer a, nil when none came.
func (b *Batch) back(size int, a *Answer) {
	b.mu.Lock()
	defer b.mu.Unlock()
	class := credits.ClassOf(size)
	b.away[class]--
	if a == nil || a.Body == nil {
		return
	}
	if a.Status == http.StatusOK && b.left[class] > 0 {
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

// fetch asks the hub for the keys of the nodes that may run bodies from smallest to largest. A node can be too dear for a small
// request and not for a large one, where the highest price is the same for all, and the other way round. So the hub is
// asked for both, if they are of two size classes and a node costs something. The second list is the newer one and the
// one whose order tells the prices apart.
func (b *Batch) fetch(ctx context.Context, smallest, largest int) ([]KeyEntry, error) {
	keys, err := b.c.KeysFor(ctx, b.model, largest)
	if err != nil || credits.ClassOf(smallest) == credits.ClassOf(largest) ||
		!slices.ContainsFunc(keys, costs) {
		return keys, err
	}
	both, err := b.c.KeysFor(ctx, b.model, smallest)
	return slices.DeleteFunc(both, func(k KeyEntry) bool {
		return !slices.ContainsFunc(keys, func(l KeyEntry) bool { return l.Node == k.Node })
	}), err
}

// Run is Client.Run for one input. Many goroutines may call it at once; those that find no device left share one answer.
func (b *Batch) Run(ctx context.Context, contentType string, body []byte) (*Answer, error) {
	size := RequestSize(contentType, len(body))
	for renewed := false; ; {
		k, list, last, err := b.next(ctx, size)
		if k == nil {
			return last, err
		}
		a, err := b.c.send(ctx, k, b.model, contentType, body)
		b.back(size, a)
		if err != nil {
			return nil, err
		}
		if a.Body != nil {
			return a, nil
		}
		switch a.Code() {
		case "job_key_unknown":
			err = b.unknown(ctx, size, k.JobKey.KID, list, a, !renewed)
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

// next is the key to seal an envelope of size bytes to, with the number of its list. Without one it is the last refusal,
// which says why, or an error.
func (b *Batch) next(ctx context.Context, size int) (*KeyEntry, int, *Answer, error) {
	if err := b.lock(ctx); err != nil {
		return nil, 0, nil, err
	}
	defer b.unlock()
	class := credits.ClassOf(size)
	if b.stale || !slices.Contains(b.classes, class) { // a run that came back refused may find a list for other sizes
		if err := b.renew(ctx, size); err != nil {
			return nil, 0, nil, err
		}
	}
	if b.short != nil {
		return nil, 0, nil, b.short
	}
	k, err := b.c.trusted(b.keys, b.refused)
	if err != nil {
		if b.last != nil {
			return nil, 0, b.last, nil
		}
		return nil, 0, nil, err
	}
	b.mu.Lock()
	b.away[class]++
	b.mu.Unlock()
	return k, b.list, nil, nil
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
func (b *Batch) unknown(ctx context.Context, size int, kid string, list int, a *Answer, fetch bool) error {
	if err := b.lock(ctx); err != nil {
		return err
	}
	defer b.unlock()
	if fetch && list == b.list {
		if err := b.renew(ctx, size); err != nil {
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
