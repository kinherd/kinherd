// SPDX-License-Identifier: Apache-2.0

package sealing

import (
	"context"
	"slices"

	"kinherd.dev/hub/server/internal/credits"
)

// Batch runs several inputs on one model with one list of job keys. What one run learns counts for all of them: the list
// it fetched again, and the devices that refused.
type Batch struct {
	c                 *Client
	model             string
	smallest, largest int

	turn    chan struct{} // held to use the fields below, also while the list is fetched: the other runs wait for it
	keys    []KeyEntry
	list    int             // the number of the list in keys, from 1
	refused map[string]bool // the kids that are not asked any more
	again   map[string]int  // the kids that got a second try, and the number of the list that gave it
	last    *Answer         // the last refusal: the answer when no device is left
}

// Batch fetches the job keys for runs on model with bodies of these sizes; the smallest and the largest are enough.
func (c *Client) Batch(ctx context.Context, model string, sizes ...int) (*Batch, error) {
	b := &Batch{c: c, model: model, turn: make(chan struct{}, 1), list: 1, refused: map[string]bool{}, again: map[string]int{}}
	if len(sizes) > 0 {
		b.smallest, b.largest = slices.Min(sizes), slices.Max(sizes)
	}
	var err error
	if b.keys, err = b.fetch(ctx); err != nil {
		return nil, err
	}
	return b, nil
}

// fetch asks the hub for the keys of the nodes that may run every body of the batch. A node can be too dear for a small
// request and not for a large one, where the highest price is the same for all, and the other way round. So the hub is
// asked for both, if they are of two size classes and a node costs something. The second list is the newer one and the
// one whose order tells the prices apart.
func (b *Batch) fetch(ctx context.Context) ([]KeyEntry, error) {
	keys, err := b.c.KeysFor(ctx, b.model, b.largest)
	small := b.smallest + MinRequest
	if err != nil || credits.ClassOf(small) == credits.ClassOf(b.largest+envelopeRoom) ||
		!slices.ContainsFunc(keys, func(k KeyEntry) bool { return len(k.Price.Credits) > 0 }) {
		return keys, err
	}
	both, err := b.c.keys(ctx, b.model, small)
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
		b.keys, b.list = keys, b.list+1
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
