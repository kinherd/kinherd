// SPDX-License-Identifier: Apache-2.0

package bridge

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHealthEndpoint(t *testing.T) {
	e := newEnv(t, opts{health: "127.0.0.1:0"})
	addr := e.b.HealthAddr()
	if addr == "" {
		t.Fatal("health endpoint not started")
	}
	if err := CheckHealth(addr, 2*time.Second); err != nil {
		t.Fatalf("connected bridge unhealthy: %v", err)
	}
	resp, err := http.Get("http://" + addr + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	var st healthStatus
	_ = json.NewDecoder(resp.Body).Decode(&st)
	resp.Body.Close()
	if resp.StatusCode != 200 || st.Status != "ok" || !st.MQTT {
		t.Fatalf("healthz %d %+v", resp.StatusCode, st)
	}

	// What the connection-down callback does: the check fails until the bridge is subscribed again.
	e.b.up.Store(false)
	if err := CheckHealth(addr, 2*time.Second); err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("disconnected bridge: %v", err)
	}
	e.b.up.Store(true)

	if r, _ := http.Get("http://" + addr + "/other"); r == nil || r.StatusCode != 404 {
		t.Fatalf("unknown path: %v", r)
	}
}

func TestHealthOffAndNothingListening(t *testing.T) {
	e := newEnv(t, opts{})
	if e.b.HealthAddr() != "" {
		t.Fatal("health.listen: off still listens")
	}
	if err := CheckHealth("off", time.Second); err == nil {
		t.Fatal("check against off passed")
	}
	if err := CheckHealth("127.0.0.1:1", time.Second); err == nil {
		t.Fatal("check against a closed port passed")
	}
}

func TestHealthListenFromConfig(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "b.yaml")
	// The healthcheck reads only health.listen: secrets files need not be readable.
	_ = os.WriteFile(p, []byte("hub:\n  keyFile: /nonexistent\nhealth:\n  listen: 127.0.0.1:9200\n"), 0o600)
	if a, err := HealthListen(p); err != nil || a != "127.0.0.1:9200" {
		t.Fatalf("HealthListen = %q, %v", a, err)
	}
	_ = os.WriteFile(p, []byte("hub: {}\n"), 0o600)
	if a, err := HealthListen(p); err != nil || a != DefaultHealthListen {
		t.Fatalf("default = %q, %v", a, err)
	}
	if _, err := HealthListen(filepath.Join(dir, "missing.yaml")); err == nil {
		t.Fatal("missing config passed")
	}
}

func TestHealthListenValidated(t *testing.T) {
	_, err := ParseConfig([]byte(minimalConfig(t) + "health:\n  listen: nope\n"))
	if err == nil || !strings.Contains(err.Error(), "health.listen") {
		t.Fatalf("bad health.listen accepted: %v", err)
	}
	c, err := ParseConfig([]byte(minimalConfig(t)))
	if err != nil || c.Health.Listen != DefaultHealthListen {
		t.Fatalf("default health.listen %q, %v", c.Health.Listen, err)
	}
}

func minimalConfig(t *testing.T) string {
	t.Helper()
	k := filepath.Join(t.TempDir(), "k")
	_ = os.WriteFile(k, []byte(testKey), 0o600)
	return fmt.Sprintf("hub:\n  url: http://hub:8080\n  allowPlainHTTP: true\n  keyFile: %s\nmqtt:\n  url: mqtt://broker:1883\n", k)
}

// Seen live with Home Assistant: an embedding model's 768 floats put ~15 KB into the sensor's attributes and
// the recorder refused them ("exceed maximum size of 16384 bytes"), and the sensor's state was empty.
func TestEmbeddingCompactForHomeAssistant(t *testing.T) {
	vec := make([]string, 768)
	for i := range vec {
		vec[i] = "-0.0257125161588192"
	}
	hub := func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"model":{"id":"clip","version":"1"},"output":{"embedding":[%s],"dims":768},"ms":9,"servedBy":"phone"}`, strings.Join(vec, ","))
	}
	e := newEnv(t, opts{hub: hub})
	e.publish("aigw/request/clip", []byte(`{"id":"e1","image":"/9j/4A=="}`))

	full := e.next("aigw/result/clip/e1").payload
	var r struct {
		Output map[string]json.RawMessage `json:"output"`
	}
	if err := json.Unmarshal(full, &r); err != nil {
		t.Fatal(err)
	}
	var emb []float64
	if json.Unmarshal(r.Output["embedding"], &emb) != nil || len(emb) != 768 {
		t.Fatalf("result topic lost the embedding: %.200s", full)
	}

	for _, p := range [][]byte{e.retained("aigw/state/model/clip"), e.next("aigw/event/model/clip").payload} {
		if len(p) == 0 || len(p) > 4096 {
			t.Fatalf("HA payload of %d bytes", len(p))
		}
		var h struct {
			OK     bool                       `json:"ok"`
			Output map[string]json.RawMessage `json:"output"`
		}
		var o struct {
			Omitted bool `json:"omitted"`
			Length  int  `json:"length"`
			Bytes   int  `json:"bytes"`
		}
		if err := json.Unmarshal(p, &h); err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		_ = json.Unmarshal(h.Output["embedding"], &o)
		if !h.OK || !o.Omitted || o.Length != 768 || o.Bytes < 768*10 {
			t.Fatalf("HA payload %s", p)
		}
		if !strings.Contains(string(p), `"dims":768`) {
			t.Fatalf("small output dropped: %s", p)
		}
	}
}
