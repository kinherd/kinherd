// SPDX-License-Identifier: Apache-2.0

package bridge

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func keyFile(t *testing.T) string {
	p := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(p, []byte(testKey), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestConfigDefaults(t *testing.T) {
	c, err := ParseConfig([]byte(fmt.Sprintf("hub: {url: https://hub.example/, keyFile: %s}\nmqtt: {url: mqtt://broker:1883}\n", keyFile(t))))
	if err != nil {
		t.Fatal(err)
	}
	if c.Hub.URL != "https://hub.example" || !*c.Hub.OwnNodesOnly || *c.Hub.Retries != 2 || c.Hub.key != testKey ||
		c.MQTT.TopicPrefix != "aigw" || *c.MQTT.QoS != 1 || c.Limits.MaxPayloadKB != 8192 || c.Limits.RatePerMinute != 30 ||
		!*c.Discovery.Enabled || c.Discovery.Prefix != "homeassistant" || c.TopK != 5 {
		t.Fatalf("defaults %+v", c)
	}
}

func TestConfigErrors(t *testing.T) {
	kf := keyFile(t)
	for name, tc := range map[string]struct{ yaml, want string }{
		"unknown key":       {"hub: {url: https://h, keyFile: " + kf + "}\nmqtt: {url: mqtt://b}\nbogus: 1", "bogus"},
		"no key file":       {"hub: {url: https://h}\nmqtt: {url: mqtt://b}", "hub.keyFile is required"},
		"missing key file":  {"hub: {url: https://h, keyFile: /nonexistent/k}\nmqtt: {url: mqtt://b}", "hub.keyFile"},
		"bad scheme":        {"hub: {url: https://h, keyFile: " + kf + "}\nmqtt: {url: 'http://b'}", "mqtt.url"},
		"wildcard prefix":   {"hub: {url: https://h, keyFile: " + kf + "}\nmqtt: {url: mqtt://b, topicPrefix: 'a/#'}", "topicPrefix"},
		"rules w/o url":     {"hub: {url: https://h, keyFile: " + kf + "}\nmqtt: {url: mqtt://b}\nfrigate: {rules: [{name: x, model: m}]}", "need frigate.url"},
		"bad rule":          {"hub: {url: https://h, keyFile: " + kf + "}\nmqtt: {url: mqtt://b}\nfrigate: {url: 'http://f:5000', rules: [{name: X!, model: m, on: [start]}]}", "on: new, update or end"},
		"qos 2":             {"hub: {url: https://h, keyFile: " + kf + "}\nmqtt: {url: mqtt://b, qos: 2}", "mqtt.qos"},
		"hub url creds":     {"hub: {url: 'https://u:p@h', keyFile: " + kf + "}\nmqtt: {url: mqtt://b}", "hub.url: no credentials"},
		"mqtt url creds":    {"hub: {url: https://h, keyFile: " + kf + "}\nmqtt: {url: 'mqtt://u:p@b'}", "mqtt.url: no credentials"},
		"frigate url creds": {"hub: {url: https://h, keyFile: " + kf + "}\nmqtt: {url: mqtt://b}\nfrigate: {url: 'http://u:p@f', rules: [{name: x, model: m}]}", "frigate.url: no credentials"},
	} {
		_, err := ParseConfig([]byte(tc.yaml))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err %v, want %q", name, err, tc.want)
		}
	}
}

func TestHubRetryAfterAndQuota(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "quota") {
			w.WriteHeader(429)
			fmt.Fprint(w, `{"error":{"code":"quota_exceeded","message":"daily quota"}}`)
			return
		}
		if n.Add(1) == 1 {
			w.Header().Set("Retry-After", "3")
			w.WriteHeader(429)
			fmt.Fprint(w, `{"error":{"code":"busy","message":"queue full"}}`)
			return
		}
		fmt.Fprint(w, `{"model":{"id":"m","version":"1"},"output":{"labels":[]},"ms":1}`)
	}))
	defer srv.Close()
	r := 2
	own := false
	h, err := newHubClient(HubConfig{URL: srv.URL, key: testKey, OwnNodesOnly: &own, Retries: &r, TimeoutSec: 5}, "t")
	if err != nil {
		t.Fatal(err)
	}
	var slept []time.Duration
	h.sleep = func(_ context.Context, d time.Duration) error { slept = append(slept, d); return nil }
	if _, err := h.Run(context.Background(), "m", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if len(slept) != 1 || slept[0] != 3*time.Second {
		t.Fatalf("slept %v, want [3s] from Retry-After", slept)
	}
	slept = nil
	_, err = h.Run(context.Background(), "quota", []byte("x"))
	if ae := asAPIError(err); ae.Code != "quota_exceeded" || len(slept) != 0 {
		t.Fatalf("quota: %v, slept %v (a daily quota is not retried)", err, slept)
	}
}

// Numbers that cannot work are refused at start; large ones that do work still load.
func TestConfigNumbers(t *testing.T) {
	kf := keyFile(t)
	parse := func(line string) error {
		_, err := ParseConfig([]byte("hub: {url: https://h, keyFile: " + kf + "}\nmqtt: {url: mqtt://b" + line))
		return err
	}
	for key, bad := range map[string]string{
		"topK":                   "}\ntopK: -1",
		"limits.maxQueueWaitSec": "}\nlimits: {maxQueueWaitSec: -5}",
		"limits.dedupeTTLMin":    "}\nlimits: {dedupeTTLMin: 999999999999}", // over the range of a time.Duration
		"limits.dedupeMax":       "}\nlimits: {dedupeMax: -1}",
		"mqtt.keepAliveSec":      ", keepAliveSec: 65536}", // 0 on the wire: keep-alive off
		"frigate.timeoutSec":     "}\nfrigate: {timeoutSec: -1}",
	} {
		if err := parse(bad); err == nil || !strings.Contains(err.Error(), key+": ") {
			t.Errorf("%s: err %v", key, err)
		}
	}
	if err := parse(", keepAliveSec: 65535}\ntopK: 9999999\nlimits: {maxQueueWaitSec: 86400, dedupeTTLMin: 2880, dedupeMax: 99999999, ratePerMinute: 100000000}\nfrigate: {timeoutSec: 3600}"); err != nil {
		t.Errorf("large numbers refused: %v", err)
	}
}

func TestDedupeTTLAndBound(t *testing.T) {
	d := newDedupe(time.Minute, 3)
	now := time.Unix(1000, 0)
	d.now = func() time.Time { return now }
	if !d.First("a") || d.First("a") {
		t.Fatal("a")
	}
	now = now.Add(2 * time.Minute)
	if !d.First("a") {
		t.Fatal("a after ttl")
	}
	for _, k := range []string{"b", "c", "d", "e"} {
		d.First(k)
	}
	if len(d.seen) > 3 {
		t.Fatalf("size %d", len(d.seen))
	}
	d.Forget("e")
	if !d.First("e") {
		t.Fatal("forgotten key")
	}
}

func TestLimiterSpacing(t *testing.T) {
	l := newLimiter(600) // 100 ms apart; the first 6 calls are free (burst), the 8th waits ~200 ms
	start := time.Now()
	for range 8 {
		if err := l.Wait(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if el := time.Since(start); el < 150*time.Millisecond || el > 2*time.Second {
		t.Fatalf("8 calls at 600/min took %v", el)
	}
}

func TestSnapshotURL(t *testing.T) {
	crop := true
	r := FrigateRule{Crop: &crop, Height: 300}
	got := r.snapshotURL("http://frigate:5000", "1700.5-ab")
	if got != "http://frigate:5000/api/events/1700.5-ab/snapshot.jpg?bbox=0&crop=1&h=300&timestamp=0" {
		t.Fatal(got)
	}
}

func TestExampleConfigParses(t *testing.T) {
	b, err := os.ReadFile("../../bridge.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("AIGW_BRIDGE_HUB_KEY_FILE", keyFile(t))
	t.Setenv("AIGW_BRIDGE_MQTT_PASSWORD_FILE", keyFile(t))
	if _, err := ParseConfig(b); err != nil {
		t.Fatal(err)
	}
}
