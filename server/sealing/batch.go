// SPDX-License-Identifier: Apache-2.0

package sealing

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"

	"kinherd.dev/hub/server/internal/credits"
)

// Batch runs several inputs on one model with one list of job keys. What one run learns counts for all of them: the list
// it fetched again, and the devices that refused.
type Batch struct {
	c                 *Client
	model             string
	smallest, largest int
	dear              map[string]bool // the nodes on which the account cannot pay all runs: none of them goes there

	turn    chan struct{} // held to use the fields below, also while the list is fetched: the other runs wait for it
	keys    []KeyEntry
	list    int             // the number of the list in keys, from 1
	refused map[string]bool // the kids that are not asked any more
	again   map[string]int  // the kids that got a second try, and the number of the list that gave it
	last    *Answer         // the last refusal: the answer when no device is left
}

// Batch fetches the job keys for runs on model, one for each of these envelope sizes (RequestSize). When the account's
// credits do not cover all of them on any node, it is refused here, before the first one is sent and paid.
func (c *Client) Batch(ctx context.Context, model string, sizes ...int) (*Batch, error) {
	b := &Batch{c: c, model: model, turn: make(chan struct{}, 1), list: 1, refused: map[string]bool{}, again: map[string]int{}}
	if len(sizes) > 0 {
		b.smallest, b.largest = slices.Min(sizes), slices.Max(sizes)
	}
	var err error
	if b.keys, err = b.fetch(ctx); err == nil && len(sizes) > 1 { // the hub checks a single run itself
		err = b.cover(ctx, sizes)
	}
	if err != nil {
		return nil, err
	}
	return b, nil
}

// cover leaves out the nodes on which runs of these sizes cost more together than the account has. Nothing is held for
// them: what another program spends meanwhile can still end the batch in its middle.
func (b *Batch) cover(ctx context.Context, sizes []int) error {
	if !slices.ContainsFunc(b.keys, func(k KeyEntry) bool { return len(k.Price.Credits) > 0 }) {
		return nil
	}
	available, err := b.available(ctx)
	if err != nil || available == nil {
		return err
	}
	runs := map[credits.SizeClass]credits.Micro{}
	for _, n := range sizes {
		runs[credits.ClassOf(n)]++
	}
	b.dear = map[string]bool{}
	totals := map[string]credits.Micro{}
	for _, k := range b.keys {
		var total credits.Micro
		for class, n := range runs {
			p, _ := credits.Parse(k.Price.Credits[string(class)].String())
			total += n * p
		}
		totals[k.Node], b.dear[k.Node] = total, total > max(*available, 0)
	}
	eligible := b.eligible(b.keys)
	if b.keys = b.payable(eligible); len(b.keys) > 0 || len(eligible) == 0 {
		return nil
	}
	least := credits.Max
	for _, k := range eligible {
		least = min(least, totals[k.Node])
	}
	body, _ := json.Marshal(map[string]any{"error": map[string]string{"code": "insufficient_credits", "message": fmt.Sprintf(
		"%d requests to %s cost %s credits together on the cheapest shared device and you have %s available; your own devices run %[2]s for free",
		len(sizes), b.model, least, *available)}})
	return &KeysError{Status: http.StatusPaymentRequired, Body: body}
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

// payable is keys without the nodes on which the account cannot pay all runs.
func (b *Batch) payable(keys []KeyEntry) []KeyEntry {
	var out []KeyEntry
	for _, k := range keys {
		if !b.dear[k.Node] {
			out = append(out, k)
		}
	}
	return out
}

// available is what the key's account can spend now, nil when the hub does not tell this key.
func (b *Batch) available(ctx context.Context) (*credits.Micro, error) {
	res, body, err := b.c.do(ctx, http.MethodGet, "/v1/credits", "", nil)
	if err != nil {
		return nil, err
	}
	if res.StatusCode == http.StatusForbidden || res.StatusCode == http.StatusNotFound {
		return nil, nil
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
	return out.Available, nil
}

// fetch asks the hub for the keys of the nodes that may run every body of the batch. A node can be too dear for a small
// request and not for a large one, where the highest price is the same for all, and the other way round. So the hub is
// asked for both, if they are of two size classes and a node costs something. The second list is the newer one and the
// one whose order tells the prices apart.
func (b *Batch) fetch(ctx context.Context) ([]KeyEntry, error) {
	keys, err := b.c.KeysFor(ctx, b.model, b.largest)
	if err != nil || credits.ClassOf(b.smallest) == credits.ClassOf(b.largest) ||
		!slices.ContainsFunc(keys, func(k KeyEntry) bool { return len(k.Price.Credits) > 0 }) {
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
		keys, err := b.fetch(ctx)
		if err != nil {
			return err
		}
		b.keys, b.list = b.payable(b.eligible(keys)), b.list+1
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
			return len(b.keys[i].Price.Credits) > 0
		}
	}
	return false
}
