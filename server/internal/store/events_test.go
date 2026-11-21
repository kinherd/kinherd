// SPDX-License-Identifier: Apache-2.0

package store

import (
	"encoding/json"
	"testing"
	"time"
)

func TestEventOutbox(t *testing.T) {
	s := open(t)
	now := time.Now()
	id := DerivedEventID("usage.daily", "2", "2026-11-20")
	if id != DerivedEventID("usage.daily", "2", "2026-11-20") || id == DerivedEventID("usage.daily", "3", "2026-11-20") || len(id) != 36 {
		t.Fatalf("derived id %q", id)
	}
	added, err := s.AddEvent(id, "usage.daily", 2, now, map[string]int{"requests": 5})
	if err != nil || !added {
		t.Fatalf("add: %v %v", added, err)
	}
	if added, err := s.AddEvent(id, "usage.daily", 2, now, map[string]int{"requests": 6}); err != nil || added {
		t.Fatalf("the same id was recorded twice: %v %v", added, err)
	}
	for i := 0; i < 4; i++ {
		if _, err := s.AddEvent(RandomEventID(), "node.paired", int64(2+i%2), now, map[string]int{"node": i}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.AddEvent(RandomEventID(), "x", 1, now, map[string]string{"pad": string(make([]byte, MaxEventBody))}); err == nil {
		t.Fatal("an oversized event was recorded")
	}

	// The feed: cursor pages, owner filter, the body is the event JSON.
	all, _ := s.EventsAfter(0, 100, AllOwners)
	if len(all) != 5 {
		t.Fatalf("events %d", len(all))
	}
	var ev Event
	if err := json.Unmarshal(all[0].Body, &ev); err != nil || ev.ID != id || ev.Type != "usage.daily" || ev.Owner != 2 || string(ev.Data) != `{"requests":5}` {
		t.Fatalf("body %s", all[0].Body)
	}
	p1, _ := s.EventsAfter(0, 2, AllOwners)
	p2, _ := s.EventsAfter(p1[1].Seq, 2, AllOwners)
	p3, _ := s.EventsAfter(p2[1].Seq, 2, AllOwners)
	if len(p1) != 2 || len(p2) != 2 || len(p3) != 1 || p2[0].Seq <= p1[1].Seq || p3[0].Seq != all[4].Seq {
		t.Fatalf("pages %v %v %v", p1, p2, p3)
	}
	if o3, _ := s.EventsAfter(0, 100, 3); len(o3) != 2 {
		t.Fatalf("owner 3: %d", len(o3))
	}

	// Delivery states.
	due, _ := s.DueEvents(now, 10)
	if len(due) != 5 {
		t.Fatalf("due %d", len(due))
	}
	_ = s.EventDelivered(due[0].Seq, 204, now)
	_ = s.EventRetry(due[1].Seq, 503, now.Add(time.Hour))
	_ = s.EventFailed(due[2].Seq, 400, now)
	if d, _ := s.DueEvents(now, 10); len(d) != 2 {
		t.Fatalf("due after outcomes %d", len(d))
	}
	if d, _ := s.DueEvents(now.Add(2*time.Hour), 10); len(d) != 3 {
		t.Fatalf("due after the retry time %d", len(d))
	}
	if next, ok := s.NextEventDue(); !ok || next.After(now.Add(time.Second)) {
		t.Fatalf("next due %v %v", next, ok)
	}
	got, _ := s.EventsAfter(0, 3, AllOwners)
	if got[0].State() != EventDelivered || got[1].State() != EventPending || got[1].Attempts != 1 || got[1].LastStatus != 503 || got[2].State() != EventFailed {
		t.Fatalf("states %+v", got)
	}
}

func TestEventRetention(t *testing.T) {
	s := open(t)
	now := time.Now()
	old, _ := s.AddEvent(RandomEventID(), "a", 1, now.AddDate(0, 0, -31), struct{}{})
	_, _ = s.AddEvent(RandomEventID(), "b", 1, now.AddDate(0, 0, -29), struct{}{})
	if !old {
		t.Fatal("not added")
	}
	last, _ := s.EventsAfter(0, 10, AllOwners)
	n, err := s.PruneEvents(30, now)
	if err != nil || n != 1 {
		t.Fatalf("pruned %d %v", n, err)
	}
	left, _ := s.EventsAfter(0, 10, AllOwners)
	if len(left) != 1 || left[0].Type != "b" {
		t.Fatalf("left %+v", left)
	}
	// Cursors never go back: a new event after pruning gets a higher seq than any pruned one.
	_, _ = s.AddEvent(RandomEventID(), "c", 1, now, struct{}{})
	after, _ := s.EventsAfter(last[1].Seq, 10, AllOwners)
	if len(after) != 1 || after[0].Type != "c" {
		t.Fatalf("after prune %+v", after)
	}
	if _, err := s.PruneEvents(0, now); err == nil {
		t.Fatal("retention 0 accepted")
	}
}
