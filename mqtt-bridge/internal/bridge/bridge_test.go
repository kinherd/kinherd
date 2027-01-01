// SPDX-License-Identifier: Apache-2.0

package bridge

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/paho"
	mqtt "github.com/mochi-mqtt/server/v2"
	"github.com/mochi-mqtt/server/v2/hooks/auth"
	"github.com/mochi-mqtt/server/v2/listeners"
	"github.com/mochi-mqtt/server/v2/packets"
)

// The tests run a real MQTT v5 broker (mochi-mqtt) in process, a fake hub and a fake Frigate (httptest),
// and the bridge between them. Nothing leaves 127.0.0.1.

const testKey = "sk-aigw-test0000000000000000000000000000000000000"

var jpeg = append([]byte{0xFF, 0xD8, 0xFF, 0xE0}, bytes.Repeat([]byte("img"), 100)...)

type msg struct {
	topic   string
	payload []byte
	corr    []byte // MQTT v5 correlation data
}

type env struct {
	t       *testing.T
	broker  *mqtt.Server
	msgs    chan msg
	b       *Bridge
	hubHits atomic.Int32
	fetches map[string]*atomic.Int32
	pending []msg
	stop    func() // ends the bridge and waits for it
}

type opts struct {
	yaml    string           // extra config lines (top level)
	hub     http.HandlerFunc // default: classify OK
	ledger  *auth.Ledger     // broker auth; nil = allow all
	hook    mqtt.Hook        // broker auth hook instead of ledger
	tweak   func(*Bridge)    // runs after New, before Run
	mqttCfg string           // extra lines under mqtt:
	limits  string           // extra lines under limits:
	hubURL  string           // instead of the fake hub's
	health  string           // health.listen (default off)
	drain   time.Duration    // default 2 s
}

func classifyOK(t *testing.T, want []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get("Authorization") != "Bearer "+testKey {
			t.Errorf("hub: Authorization = %q", r.Header.Get("Authorization"))
		}
		if r.Header.Get("X-Max-Price") != "0" {
			t.Errorf("hub: X-Max-Price = %q, want 0 (own nodes only)", r.Header.Get("X-Max-Price"))
		}
		if want != nil && !bytes.Equal(body, want) {
			t.Errorf("hub: body of %d bytes, want %d", len(body), len(want))
		}
		model := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/models/"), "/run")
		fmt.Fprintf(w, `{"model":{"id":%q,"version":"3"},"output":{"labels":[{"label":"sparrow","score":0.2},{"label":"robin","score":0.7},{"label":"tit","score":0.1}]},"ms":42,"backend":"npu","servedBy":"tv","via":"hub"}`, model)
	}
}

func newEnv(t *testing.T, o opts) *env {
	t.Helper()
	e := &env{t: t, msgs: make(chan msg, 1000), fetches: map[string]*atomic.Int32{}}

	broker := mqtt.New(&mqtt.Options{InlineClient: true, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if o.hook != nil {
		if err := broker.AddHook(o.hook, nil); err != nil {
			t.Fatal(err)
		}
	} else if o.ledger != nil {
		if err := broker.AddHook(new(auth.Hook), &auth.Options{Ledger: o.ledger}); err != nil {
			t.Fatal(err)
		}
	} else if err := broker.AddHook(new(auth.AllowHook), nil); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err := broker.AddListener(listeners.NewNet("t", ln)); err != nil {
		t.Fatal(err)
	}
	go func() { _ = broker.Serve() }()
	t.Cleanup(func() { _ = broker.Close() })
	if err := broker.Subscribe("#", 1, func(_ *mqtt.Client, _ packets.Subscription, pk packets.Packet) {
		e.msgs <- msg{pk.TopicName, append([]byte(nil), pk.Payload...), append([]byte(nil), pk.Properties.CorrelationData...)}
	}); err != nil {
		t.Fatal(err)
	}
	e.broker = broker

	h := o.hub
	if h == nil {
		h = classifyOK(t, nil)
	}
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.hubHits.Add(1)
		h(w, r)
	}))
	t.Cleanup(hub.Close)

	frigate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// /api/events/<id>/snapshot.jpg
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/events/"), "/snapshot.jpg")
		if c := e.fetches[id]; c != nil {
			c.Add(1)
		}
		if r.URL.Query().Get("crop") != "1" {
			t.Errorf("frigate: snapshot without crop=1: %s", r.URL.RawQuery)
		}
		if id == "missing" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(snapshotFor(id))
	}))
	t.Cleanup(frigate.Close)

	hubURL := hub.URL
	if o.hubURL != "" {
		hubURL = o.hubURL
	}
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "hub.key")
	if err := os.WriteFile(keyFile, []byte(testKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pwFile := filepath.Join(dir, "mqtt.pw")
	_ = os.WriteFile(pwFile, []byte("s3cret\n"), 0o600)
	y := fmt.Sprintf(`
hub:
  url: %s
  keyFile: %s
  retries: 1
mqtt:
  url: mqtt://%s
  keepAliveSec: 5
%s
models: [bird, clip]
limits:
  workers: 1
  ratePerMinute: -1
%s
frigate:
  url: %s
  rules:
    - name: birds
      model: bird
      labels: [bird]
      cameras: [garden]
      minScore: 0.5
    - name: anycam
      model: bird
      labels: [cat]
logLevel: error
health:
  listen: %s
%s`, hubURL, keyFile, ln.Addr(), indent(strings.ReplaceAll(o.mqttCfg, "PWFILE", pwFile)), indent(o.limits), frigate.URL, cmp.Or(o.health, "off"), o.yaml)
	cfg, err := ParseConfig([]byte(y))
	if err != nil {
		t.Fatalf("config: %v\n%s", err, y)
	}
	b, err := New(cfg, "test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	e.b = b
	if o.tweak != nil {
		o.tweak(b)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = b.Run(ctx, cmp.Or(o.drain, 2*time.Second)); close(done) }()
	e.stop = func() { cancel(); <-done }
	t.Cleanup(e.stop)
	select {
	case <-b.Ready:
	case <-time.After(10 * time.Second):
		t.Fatal("bridge did not connect")
	}
	return e
}

func indent(s string) string {
	if s == "" {
		return ""
	}
	return "  " + strings.ReplaceAll(strings.TrimSpace(s), "\n", "\n  ")
}

func snapshotFor(id string) []byte { return append(append([]byte(nil), jpeg...), id...) }

func (e *env) publish(topic string, payload []byte) {
	e.t.Helper()
	if err := e.broker.Publish(topic, payload, false, 1); err != nil {
		e.t.Fatal(err)
	}
}

// next returns the oldest unread message whose topic starts with prefix; others stay unread.
func (e *env) next(prefix string) msg {
	e.t.Helper()
	for i, m := range e.pending {
		if strings.HasPrefix(m.topic, prefix) {
			e.pending = append(e.pending[:i:i], e.pending[i+1:]...)
			return m
		}
	}
	deadline := time.After(10 * time.Second)
	for {
		select {
		case m := <-e.msgs:
			if strings.HasPrefix(m.topic, prefix) {
				return m
			}
			e.pending = append(e.pending, m)
		case <-deadline:
			e.t.Fatalf("no message on %s*", prefix)
		}
	}
}

func decode(t *testing.T, b []byte) Result {
	t.Helper()
	var r Result
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatalf("result %s: %v", b, err)
	}
	return r
}

func (e *env) retained(topic string) []byte {
	ps := e.broker.Topics.Messages(topic)
	if len(ps) == 0 {
		return nil
	}
	return ps[0].Payload
}

func TestRequestResult(t *testing.T) {
	e := newEnv(t, opts{hub: classifyOK(t, jpeg)})

	// JSON request with an id and a base64 image.
	req, _ := json.Marshal(map[string]string{"id": "r-1", "image": base64.StdEncoding.EncodeToString(jpeg)})
	e.publish("aigw/request/bird", req)
	m := e.next("aigw/result/bird/")
	if m.topic != "aigw/result/bird/r-1" {
		t.Fatalf("topic %s", m.topic)
	}
	r := decode(t, m.payload)
	if !r.OK || r.Label != "robin" || r.Score == nil || *r.Score != 0.7 || len(r.Labels) != 3 || r.ServedBy != "tv" ||
		r.Source != "request" || r.Version != "3" || r.Labels[0].Label != "robin" {
		t.Fatalf("result %s", m.payload)
	}
	ev := decode(t, e.next("aigw/event/model/bird").payload)
	if ev.EventType != "result" || ev.ID != "r-1" {
		t.Fatalf("event %+v", ev)
	}
	if st := e.retained("aigw/state/model/bird"); st == nil || decode(t, st).Label != "robin" {
		t.Fatalf("retained state %s", st)
	}

	// Raw image bytes: an id is generated.
	e.publish("aigw/request/bird", jpeg)
	m = e.next("aigw/result/bird/")
	if id := strings.TrimPrefix(m.topic, "aigw/result/bird/"); !idRe.MatchString(id) || id == "r-1" {
		t.Fatalf("generated id topic %s", m.topic)
	}
	if !decode(t, m.payload).OK {
		t.Fatalf("raw result %s", m.payload)
	}
}

func TestTopK(t *testing.T) {
	e := newEnv(t, opts{yaml: "topK: 1"})
	e.publish("aigw/request/bird", []byte(`{"id":"k","image":"`+base64.StdEncoding.EncodeToString(jpeg)+`"}`))
	r := decode(t, e.next("aigw/result/bird/k").payload)
	if len(r.Labels) != 1 || r.Label != "robin" {
		t.Fatalf("topK 1: %+v", r.Labels)
	}
}

func TestFrigateEventSnapshotResult(t *testing.T) {
	var got atomic.Value
	e := newEnv(t, opts{hub: func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got.Store(b)
		classifyOK(t, nil)(w, r)
	}})
	e.fetches["1700000000.5-abc"] = new(atomic.Int32)
	e.publish("frigate/events", frigateMsg("new", "1700000000.5-abc", "garden", "bird", 0.8))
	m := e.next("aigw/result/bird/")
	if m.topic != "aigw/result/bird/1700000000.5-abc" {
		t.Fatalf("topic %s", m.topic)
	}
	r := decode(t, m.payload)
	if !r.OK || r.Source != "frigate" || r.Camera != "garden" || r.Rule != "birds" || r.FrigateLabel != "bird" || r.Label != "robin" {
		t.Fatalf("result %s", m.payload)
	}
	if b, _ := got.Load().([]byte); !bytes.Equal(b, snapshotFor("1700000000.5-abc")) {
		t.Fatalf("hub got %d bytes, not the snapshot", len(b))
	}
	if st := e.retained("aigw/state/frigate/birds/garden"); st == nil {
		t.Fatal("no retained frigate state")
	}
	if ev := decode(t, e.next("aigw/event/frigate/birds/garden").payload); ev.EventType != "result" {
		t.Fatalf("event %+v", ev)
	}
}

func frigateMsg(typ, id, camera, label string, score float64) []byte {
	b, _ := json.Marshal(map[string]any{"type": typ,
		"before": map[string]any{"id": id, "camera": camera, "label": label},
		"after":  map[string]any{"id": id, "camera": camera, "label": label, "score": score, "top_score": score, "false_positive": false}})
	return b
}

func TestFrigateDuplicateEventIgnored(t *testing.T) {
	e := newEnv(t, opts{})
	e.fetches["ev1"], e.fetches["ev2"] = new(atomic.Int32), new(atomic.Int32)
	e.publish("frigate/events", frigateMsg("new", "ev1", "garden", "bird", 0.8))
	e.publish("frigate/events", frigateMsg("update", "ev1", "garden", "bird", 0.9))
	e.publish("frigate/events", frigateMsg("update", "ev1", "garden", "bird", 0.95))
	e.publish("frigate/events", frigateMsg("new", "ev2", "garden", "bird", 0.8))
	if m := e.next("aigw/result/bird/"); m.topic != "aigw/result/bird/ev1" {
		t.Fatalf("first %s", m.topic)
	}
	if m := e.next("aigw/result/bird/"); m.topic != "aigw/result/bird/ev2" {
		t.Fatalf("second result %s, want ev2 (ev1 duplicates must be ignored)", m.topic)
	}
	if n := e.fetches["ev1"].Load(); n != 1 {
		t.Fatalf("ev1 snapshot fetched %d times", n)
	}
	if n := e.hubHits.Load(); n != 2 {
		t.Fatalf("hub called %d times, want 2", n)
	}
}

func TestFrigateFilters(t *testing.T) {
	e := newEnv(t, opts{})
	e.fetches["ok"] = new(atomic.Int32)
	e.publish("frigate/events", frigateMsg("new", "lowscore", "garden", "bird", 0.3)) // below minScore
	e.publish("frigate/events", frigateMsg("new", "person", "garden", "person", 0.9)) // label not in a rule
	e.publish("frigate/events", frigateMsg("new", "othercam", "drive", "bird", 0.9))  // camera not in rule
	e.publish("frigate/events", frigateMsg("end", "endonly", "garden", "bird", 0.9))  // type not in on
	e.publish("frigate/events", []byte(`{"type":"new","after":{"id":"../x","camera":"garden"}}`))
	e.publish("frigate/events", frigateMsg("new", "ok", "garden", "bird", 0.9))
	if m := e.next("aigw/result/bird/"); m.topic != "aigw/result/bird/ok" {
		t.Fatalf("got %s, filtered events must not run", m.topic)
	}
}

func TestFrigateSnapshotMissing(t *testing.T) {
	e := newEnv(t, opts{})
	e.publish("frigate/events", frigateMsg("new", "missing", "garden", "bird", 0.9))
	r := decode(t, e.next("aigw/result/bird/missing").payload)
	if r.OK || r.Error == nil || r.Error.Code != "image_not_found" {
		t.Fatalf("result %+v", r)
	}
	if e.hubHits.Load() != 0 {
		t.Fatal("hub called without a snapshot")
	}
}

func TestDiscovery(t *testing.T) {
	e := newEnv(t, opts{})
	if s := e.retained("aigw/bridge/status"); string(s) != "online" {
		t.Fatalf("status %q", s)
	}
	var sensor map[string]any
	if err := json.Unmarshal(e.retained("homeassistant/sensor/aigw/model_bird/config"), &sensor); err != nil {
		t.Fatalf("model sensor discovery: %v", err)
	}
	if sensor["unique_id"] != "aigw_model_bird" || sensor["state_topic"] != "aigw/state/model/bird" ||
		sensor["json_attributes_topic"] != "aigw/state/model/bird" || sensor["availability_topic"] != "aigw/bridge/status" ||
		sensor["value_template"] != "{{ value_json.label | default('ok') }}" {
		t.Fatalf("sensor %v", sensor)
	}
	dev := sensor["device"].(map[string]any)
	if ids := dev["identifiers"].([]any); len(ids) != 1 || ids[0] != "aigw_bridge" || dev["name"] != "Kinherd" || dev["sw_version"] != "test" {
		t.Fatalf("device %v", dev)
	}
	var event map[string]any
	if err := json.Unmarshal(e.retained("homeassistant/event/aigw/model_bird/config"), &event); err != nil {
		t.Fatalf("model event discovery: %v", err)
	}
	if event["unique_id"] != "aigw_model_bird_event" || event["state_topic"] != "aigw/event/model/bird" ||
		fmt.Sprint(event["event_types"]) != "[result error]" {
		t.Fatalf("event %v", event)
	}
	for _, tp := range []string{
		"homeassistant/sensor/aigw/model_clip/config",
		"homeassistant/sensor/aigw/frigate_birds_garden/config",
		"homeassistant/event/aigw/frigate_birds_garden/config",
	} {
		if e.retained(tp) == nil {
			t.Errorf("no discovery on %s", tp)
		}
	}

	// A rule without cameras announces a camera when it first sees one.
	if e.retained("homeassistant/sensor/aigw/frigate_anycam_porch/config") != nil {
		t.Fatal("announced before seen")
	}
	e.fetches["c1"] = new(atomic.Int32)
	e.publish("frigate/events", frigateMsg("new", "c1", "porch", "cat", 0.9))
	e.next("aigw/result/bird/c1")
	if e.retained("homeassistant/sensor/aigw/frigate_anycam_porch/config") == nil {
		t.Fatal("dynamic camera not announced")
	}

	// Home Assistant's birth message makes the bridge announce again.
	e.drain()
	e.publish("homeassistant/status", []byte("online"))
	if m := e.next("homeassistant/sensor/"); !strings.HasSuffix(m.topic, "/config") {
		t.Fatalf("after HA birth: %s", m.topic)
	}
}

func (e *env) drain() {
	e.pending = nil
	for {
		select {
		case <-e.msgs:
		default:
			return
		}
	}
}

func TestOversizePayloadRejected(t *testing.T) {
	e := newEnv(t, opts{limits: "maxPayloadKB: 1"})
	big := append(append([]byte(nil), jpeg[:4]...), bytes.Repeat([]byte{1}, 2048)...)
	e.publish("aigw/request/bird", big)
	r := decode(t, e.next("aigw/result/bird/").payload)
	if r.OK || r.Error.Code != "payload_too_large" || r.Error.Status != 413 {
		t.Fatalf("result %+v", r)
	}
	req, _ := json.Marshal(map[string]string{"id": "big", "image": base64.StdEncoding.EncodeToString(big)})
	e.publish("aigw/request/bird", req)
	if r := decode(t, e.next("aigw/result/bird/big").payload); r.Error == nil || r.Error.Code != "payload_too_large" {
		t.Fatalf("json result %+v", r)
	}
	if ev := decode(t, e.next("aigw/event/model/bird").payload); ev.EventType != "error" {
		t.Fatalf("event %+v", ev)
	}
	if e.hubHits.Load() != 0 {
		t.Fatal("oversize payload reached the hub")
	}
	if e.retained("aigw/state/model/bird") != nil {
		t.Fatal("an error must not replace the retained state")
	}
}

func TestHubErrorResult(t *testing.T) {
	var calls atomic.Int32
	e := newEnv(t, opts{hub: func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/clip/") {
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"error":{"code":"model_not_found","message":"no node serves clip"}}`))
			return
		}
		w.WriteHeader(503)
		_, _ = w.Write([]byte(`{"error":{"code":"unavailable","message":"node offline"}}`))
	}})
	e.publish("aigw/request/bird", []byte(`{"id":"h1","image":"`+base64.StdEncoding.EncodeToString(jpeg)+`"}`))
	r := decode(t, e.next("aigw/result/bird/h1").payload)
	if r.OK || r.Error.Code != "unavailable" || r.Error.Status != 503 || r.Error.Message != "node offline" {
		t.Fatalf("result %+v", r.Error)
	}
	if n := calls.Load(); n != 2 { // retries: 1
		t.Fatalf("hub called %d times for a 503, want 2", n)
	}
	calls.Store(0)
	e.publish("aigw/request/clip", []byte(`{"id":"h2","image":"`+base64.StdEncoding.EncodeToString(jpeg)+`"}`))
	if r := decode(t, e.next("aigw/result/clip/h2").payload); r.Error == nil || r.Error.Code != "model_not_found" {
		t.Fatalf("result %+v", r)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("hub called %d times for a 404, want 1 (no retry)", n)
	}
}

func TestHubDown(t *testing.T) {
	e := newEnv(t, opts{hubURL: "http://127.0.0.1:1"}) // nothing listens
	e.publish("aigw/request/bird", []byte(`{"id":"d1","image":"`+base64.StdEncoding.EncodeToString(jpeg)+`"}`))
	r := decode(t, e.next("aigw/result/bird/d1").payload)
	if r.OK || r.Error.Code != "hub_unavailable" || strings.Contains(r.Error.Message, "127.0.0.1:1") {
		t.Fatalf("result %+v", r.Error)
	}
}

func TestDuplicateRequestIDRunsOnce(t *testing.T) {
	e := newEnv(t, opts{})
	img := base64.StdEncoding.EncodeToString(jpeg)
	e.publish("aigw/request/bird", []byte(`{"id":"dup","image":"`+img+`"}`))
	e.publish("aigw/request/bird", []byte(`{"id":"dup","image":"`+img+`"}`))
	e.publish("aigw/request/bird", []byte(`{"id":"after","image":"`+img+`"}`))
	// The duplicate is never run. While the first runs it gets no answer (no response topic: a 409 on the
	// result topic would reach whoever waits for the first); once the first is done it gets the same answer.
	var dups [][]byte
	after := false
	for !after || len(dups) == 0 {
		switch m := e.next("aigw/result/bird/"); m.topic {
		case "aigw/result/bird/dup":
			dups = append(dups, m.payload)
		case "aigw/result/bird/after":
			after = true
		default:
			t.Fatal(m.topic)
		}
	}
	for wait := time.After(200 * time.Millisecond); ; {
		select {
		case m := <-e.msgs:
			e.pending = append(e.pending, m)
			continue
		case <-wait:
		}
		break
	}
	for _, m := range e.pending {
		if m.topic == "aigw/result/bird/dup" {
			dups = append(dups, m.payload)
		}
	}
	for _, d := range dups {
		if r := decode(t, d); !r.OK || !bytes.Equal(d, dups[0]) {
			t.Fatalf("dup results %q, want only the run's answer", dups)
		}
	}
	if len(dups) > 2 {
		t.Fatalf("%d results for dup", len(dups))
	}
	if n := e.hubHits.Load(); n != 2 {
		t.Fatalf("hub hits %d", n)
	}
}

func TestRequestRefusals(t *testing.T) {
	e := newEnv(t, opts{})
	e.publish("aigw/request/secret-model", jpeg)
	if r := decode(t, e.next("aigw/result/secret-model/").payload); r.Error == nil || r.Error.Code != "model_not_allowed" {
		t.Fatalf("not allowed %+v", r)
	}
	e.publish("aigw/request/bird", []byte(`{"id":"u1","url":"http://169.254.169.254/latest/meta-data"}`))
	if r := decode(t, e.next("aigw/result/bird/u1").payload); r.Error == nil || r.Error.Code != "url_not_allowed" {
		t.Fatalf("url %+v", r)
	}
	e.publish("aigw/request/bird", []byte(`{"id":"bad/id","image":"AAAA"}`))
	if r := decode(t, e.next("aigw/result/bird/").payload); r.Error == nil || r.Error.Code != "bad_request" {
		t.Fatalf("bad id %+v", r)
	}
	e.publish("aigw/request/bird", []byte(`{"id":"j1"`))
	if r := decode(t, e.next("aigw/result/bird/").payload); r.Error == nil || r.Error.Code != "bad_request" {
		t.Fatalf("bad json %+v", r)
	}
	if e.hubHits.Load() != 0 {
		t.Fatal("a refused request reached the hub")
	}
}

func TestRequestByAllowedURL(t *testing.T) {
	e := newEnv(t, opts{hub: classifyOK(t, snapshotFor("u2"))})
	frigate := e.b.cfg.Frigate.URL // the Frigate host is always allowed
	e.publish("aigw/request/bird", []byte(`{"id":"u2","url":"`+frigate+`/api/events/u2/snapshot.jpg?crop=1"}`))
	if r := decode(t, e.next("aigw/result/bird/u2").payload); !r.OK {
		t.Fatalf("result %+v", r.Error)
	}
}

func TestQueueFullBusy(t *testing.T) {
	release := make(chan struct{})
	e := newEnv(t, opts{hub: func(w http.ResponseWriter, r *http.Request) {
		<-release
		classifyOK(t, nil)(w, r)
	}})
	t.Cleanup(func() { close(release) })
	img := base64.StdEncoding.EncodeToString(jpeg)
	// workers: 1, queueSize: 16 → 1 running + 16 queued; the 18th is busy.
	for i := range 18 {
		e.publish("aigw/request/bird", []byte(fmt.Sprintf(`{"id":"q%d","image":"%s"}`, i, img)))
		for deadline := time.Now().Add(5 * time.Second); i == 0 && e.hubHits.Load() == 0; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) { // q0 must be running before the queue fills
				t.Fatal("hub not called")
			}
		}
	}
	r := decode(t, e.next("aigw/result/bird/").payload)
	if r.ID != "q17" || r.Error == nil || r.Error.Code != "busy" {
		t.Fatalf("result %+v", r)
	}
}

func TestBrokerCredentials(t *testing.T) {
	ledger := &auth.Ledger{
		Auth: auth.AuthRules{{Username: "aigw", Password: "s3cret", Allow: true}},
		ACL:  auth.ACLRules{{Username: "aigw", Filters: auth.Filters{"#": auth.ReadWrite}}},
	}
	e := newEnv(t, opts{ledger: ledger, mqttCfg: "username: aigw\npasswordFile: PWFILE"})
	e.publish("aigw/request/bird", jpeg)
	if r := decode(t, e.next("aigw/result/bird/").payload); !r.OK {
		t.Fatalf("result %+v", r.Error)
	}
}

func TestResponseTopicRestricted(t *testing.T) {
	e := newEnv(t, opts{})
	for tp, want := range map[string]bool{
		"aigw/response/me":                true,
		"aigw/response/a/b":               true,
		"aigw/response/":                  false,
		"aigw/response/+":                 false,
		"aigw/response/#":                 false,
		"aigw/response//x":                false,
		"aigw/request/bird":               false,
		"aigw/bridge/status":              false,
		"aigw/state/model/bird":           false,
		"aigw/event/model/bird":           false,
		"homeassistant/sensor/x/y/config": false,
		"frigate/events":                  false,
	} {
		if got := e.b.responseTopicOK(tp); got != want {
			t.Errorf("responseTopicOK(%q) = %v", tp, got)
		}
	}

	forbidden := []string{"homeassistant/sensor/aigw/model_bird/config", "aigw/bridge/status", "aigw/request/bird"}
	e.drain()
	for i, tp := range forbidden {
		e.b.onRequest(&paho.Publish{Topic: "aigw/request/bird", Payload: jpeg,
			Properties: &paho.PublishProperties{ResponseTopic: tp, CorrelationData: []byte(fmt.Sprintf("bad%d", i))}})
	}
	e.b.onRequest(&paho.Publish{Topic: "aigw/request/bird", Payload: jpeg,
		Properties: &paho.PublishProperties{ResponseTopic: "aigw/response/me", CorrelationData: []byte("good")}})
	m := e.next("aigw/response/")
	if r := decode(t, m.payload); m.topic != "aigw/response/me" || r.ID != "good" || !r.OK {
		t.Fatalf("response %s %s", m.topic, m.payload)
	}
	// workers: 1, so a result sent to a refused response topic would have arrived before this one.
	for _, p := range e.pending {
		for _, tp := range forbidden {
			if p.topic == tp {
				t.Fatalf("bridge published a result to %s", tp)
			}
		}
	}
	if d := e.retained("homeassistant/sensor/aigw/model_bird/config"); !bytes.Contains(d, []byte("unique_id")) {
		t.Fatalf("discovery config overwritten: %s", d)
	}
	if s := e.retained("aigw/bridge/status"); string(s) != "online" {
		t.Fatalf("status overwritten: %s", s)
	}
	if n := e.hubHits.Load(); n != 4 {
		t.Fatalf("hub hits %d (the requests themselves still run)", n)
	}
}

func TestDynamicEntitiesCapped(t *testing.T) {
	e := newEnv(t, opts{yaml: "discovery: {maxDynamic: 1}"})
	for _, ev := range []struct{ id, cam string }{{"c1", "porch"}, {"c2", "shed"}, {"c3", "attic"}} {
		e.fetches[ev.id] = new(atomic.Int32)
		e.publish("frigate/events", frigateMsg("new", ev.id, ev.cam, "cat", 0.9))
		if r := decode(t, e.next("aigw/result/bird/"+ev.id).payload); !r.OK {
			t.Fatalf("%s: %+v (results are still published past the cap)", ev.id, r.Error)
		}
	}
	if e.retained("homeassistant/sensor/aigw/frigate_anycam_porch/config") == nil {
		t.Fatal("first dynamic camera not announced")
	}
	for _, cam := range []string{"shed", "attic"} {
		if e.retained("homeassistant/sensor/aigw/frigate_anycam_"+cam+"/config") != nil {
			t.Fatalf("%s announced past discovery.maxDynamic", cam)
		}
	}
}
