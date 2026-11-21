// SPDX-License-Identifier: Apache-2.0

package bridge

import (
	"encoding/json"
	"strings"
)

// entity is one thing Home Assistant shows: a sensor (latest label, retained state with attributes) and an
// event entity (fires on every result or error) for a requested model or for a Frigate rule on one camera.
type entity struct {
	objectID   string // unique within the bridge's nodeId
	name       string
	stateTopic string // retained, last successful result
	eventTopic string // not retained, every result and error
	icon       string
}

func (b *Bridge) modelEntity(model string) entity {
	p := b.cfg.MQTT.TopicPrefix
	return entity{
		objectID:   "model_" + slug(model),
		name:       model,
		stateTopic: p + "/state/model/" + model,
		eventTopic: p + "/event/model/" + model,
		icon:       "mdi:image-search",
	}
}

func (b *Bridge) frigateEntity(r *FrigateRule, camera string) entity {
	p := b.cfg.MQTT.TopicPrefix
	return entity{
		objectID:   "frigate_" + slug(r.Name) + "_" + slug(camera),
		name:       camera + " " + r.Name,
		stateTopic: p + "/state/frigate/" + r.Name + "/" + camera,
		eventTopic: p + "/event/frigate/" + r.Name + "/" + camera,
		icon:       "mdi:cctv",
	}
}

func slug(s string) string {
	var sb strings.Builder
	for _, c := range strings.ToLower(s) {
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' {
			sb.WriteRune(c)
		} else {
			sb.WriteByte('_')
		}
	}
	return sb.String()
}

type message struct {
	topic   string
	payload []byte
	retain  bool
}

// discoveryMessages are the retained Home Assistant MQTT discovery configs for one entity:
// <prefix>/sensor/<nodeId>/<objectId>/config and <prefix>/event/<nodeId>/<objectId>/config.
func (b *Bridge) discoveryMessages(e entity) []message {
	d := b.cfg.Discovery
	uid := d.NodeID + "_" + e.objectID
	device := map[string]any{
		"identifiers":  []string{d.NodeID + "_bridge"},
		"name":         "AI Gateway",
		"manufacturer": "Kinherd",
		"model":        "MQTT bridge",
		"sw_version":   b.version,
	}
	origin := map[string]any{"name": "kinherd-mqtt-bridge", "sw_version": b.version}
	avail := b.statusTopic()

	// A model without labels (an embedding) has no label: its state is "ok" rather than empty.
	sensor := map[string]any{
		"name":                  e.name,
		"unique_id":             uid,
		"state_topic":           e.stateTopic,
		"value_template":        "{{ value_json.label | default('ok') }}",
		"json_attributes_topic": e.stateTopic,
		"availability_topic":    avail,
		"payload_available":     "online",
		"payload_not_available": "offline",
		"icon":                  e.icon,
		"device":                device,
		"origin":                origin,
	}
	event := map[string]any{
		"name":                  e.name + " result",
		"unique_id":             uid + "_event",
		"state_topic":           e.eventTopic,
		"event_types":           []string{"result", "error"},
		"availability_topic":    avail,
		"payload_available":     "online",
		"payload_not_available": "offline",
		"icon":                  e.icon,
		"device":                device,
		"origin":                origin,
	}
	sb, _ := json.Marshal(sensor)
	eb, _ := json.Marshal(event)
	return []message{
		{topic: d.Prefix + "/sensor/" + d.NodeID + "/" + e.objectID + "/config", payload: sb, retain: true},
		{topic: d.Prefix + "/event/" + d.NodeID + "/" + e.objectID + "/config", payload: eb, retain: true},
	}
}

// staticEntities are announced at every connect: each listed model, each rule × listed camera.
// Rules without cameras announce a camera the first time one of its events matches.
func (b *Bridge) staticEntities() []entity {
	var es []entity
	for _, m := range b.cfg.Models {
		if m != "*" {
			es = append(es, b.modelEntity(m))
		}
	}
	for i := range b.cfg.Frigate.Rules {
		r := &b.cfg.Frigate.Rules[i]
		for _, c := range r.Cameras {
			es = append(es, b.frigateEntity(r, c))
		}
	}
	return es
}
