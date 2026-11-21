// SPDX-License-Identifier: Apache-2.0

package bridge

import (
	"encoding/json"
	"net/url"
	"slices"
	"strconv"
)

// frigateEvent is the part of a frigate/events message the bridge reads:
// {"type":"new"|"update"|"end","before":{…},"after":{"id","camera","label","score","top_score","current_zones",…}}.
type frigateEvent struct {
	Type  string `json:"type"`
	After struct {
		ID            string   `json:"id"`
		Camera        string   `json:"camera"`
		Label         string   `json:"label"`
		Score         float64  `json:"score"`
		TopScore      float64  `json:"top_score"`
		FalsePositive bool     `json:"false_positive"`
		CurrentZones  []string `json:"current_zones"`
		EnteredZones  []string `json:"entered_zones"`
	} `json:"after"`
}

func parseFrigateEvent(b []byte) (*frigateEvent, bool) {
	var e frigateEvent
	if json.Unmarshal(b, &e) != nil || !idRe.MatchString(e.After.ID) || !idRe.MatchString(e.After.Camera) {
		return nil, false
	}
	return &e, true
}

// matches reports whether rule r wants this event message.
func (r *FrigateRule) matches(e *frigateEvent) bool {
	a := &e.After
	if a.FalsePositive || !slices.Contains(r.On, e.Type) {
		return false
	}
	if len(r.Labels) > 0 && !slices.Contains(r.Labels, a.Label) {
		return false
	}
	if len(r.Cameras) > 0 && !slices.Contains(r.Cameras, a.Camera) {
		return false
	}
	if score := max(a.TopScore, a.Score); score < r.MinScore {
		return false
	}
	if len(r.Zones) > 0 {
		in := false
		for _, z := range r.Zones {
			if slices.Contains(a.CurrentZones, z) || slices.Contains(a.EnteredZones, z) {
				in = true
				break
			}
		}
		if !in {
			return false
		}
	}
	return true
}

// snapshotURL is Frigate's event snapshot API: GET /api/events/<id>/snapshot.jpg (works while the event is
// in progress; crop=1 cuts it to the object's box, which is what a classifier wants).
func (r *FrigateRule) snapshotURL(base, eventID string) string {
	q := url.Values{}
	q.Set("bbox", "0")
	q.Set("timestamp", "0")
	if *r.Crop {
		q.Set("crop", "1")
	}
	if r.Height > 0 {
		q.Set("h", strconv.Itoa(r.Height))
	}
	return base + "/api/events/" + url.PathEscape(eventID) + "/snapshot.jpg?" + q.Encode()
}
