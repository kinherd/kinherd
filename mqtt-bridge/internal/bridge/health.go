// SPDX-License-Identifier: Apache-2.0

package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"

	"go.yaml.in/yaml/v3"
)

// The health endpoint exists for the container's HEALTHCHECK: the image is distroless (no shell, no curl),
// so the binary itself asks (`kinherd-mqtt-bridge healthcheck`). It listens on loopback inside the container
// by default and says nothing secret: connected or not, and the queue length.

type healthStatus struct {
	Status string `json:"status"` // ok | disconnected | subscription_refused
	MQTT   bool   `json:"mqtt"`   // connected and subscribed
	Queue  int    `json:"queue"`  // jobs waiting
}

func (b *Bridge) healthHandler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/healthz" {
		http.NotFound(w, r)
		return
	}
	st := healthStatus{Status: "ok", MQTT: b.up.Load(), Queue: len(b.jobs)}
	code := http.StatusOK
	if !st.MQTT {
		st.Status, code = "disconnected", http.StatusServiceUnavailable
		if b.subFailed.Load() {
			st.Status = "subscription_refused" // connected; the log names the topic
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(st)
}

// startHealth listens on health.listen (unless "off") and serves until ctx ends.
func (b *Bridge) startHealth(ctx context.Context) error {
	addr := b.cfg.Health.Listen
	if addr == "off" {
		return nil
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("health.listen: %w", err)
	}
	b.healthAddr.Store(ln.Addr().String())
	srv := &http.Server{Handler: http.HandlerFunc(b.healthHandler), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	return nil
}

// HealthAddr is the health endpoint's bound address ("" before Run or with health.listen: off).
func (b *Bridge) HealthAddr() string {
	s, _ := b.healthAddr.Load().(string)
	return s
}

// HealthListen reads only health.listen from a config file, so the healthcheck needs no secrets.
func HealthListen(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	var c struct {
		Health HealthConfig `yaml:"health"`
	}
	if err := yaml.NewDecoder(bytes.NewReader(raw)).Decode(&c); err != nil && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("config: %w", err)
	}
	if c.Health.Listen == "" {
		return DefaultHealthListen, nil
	}
	return c.Health.Listen, nil
}

// CheckHealth asks a running bridge's health endpoint; nil means healthy.
func CheckHealth(addr string, timeout time.Duration) error {
	if addr == "off" {
		return errors.New("health.listen is off")
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("health address %q: %w", addr, err)
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	c := &http.Client{Timeout: timeout}
	resp, err := c.Get("http://" + net.JoinHostPort(host, port) + "/healthz")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var st healthStatus
	_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&st)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unhealthy: %d %s", resp.StatusCode, st.Status)
	}
	return nil
}
