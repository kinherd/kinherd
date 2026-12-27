// SPDX-License-Identifier: Apache-2.0

// Command kinherd-mqtt-bridge connects an MQTT broker (Home Assistant, Frigate) to the AI gateway hub.
//
//	kinherd-mqtt-bridge -config /config/bridge.yaml        # run
//	kinherd-mqtt-bridge -config /config/bridge.yaml -check # validate the config and secrets, then exit
//
// See docs/MQTT-BRIDGE.md and docs/HOME-ASSISTANT.md.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"kinherd.dev/hub/mqtt-bridge/internal/bridge"
	"kinherd.dev/hub/mqtt-bridge/internal/envcompat"
)

var version = "dev"

// drainTimeout is how long a SIGTERM waits for running jobs (docker-compose.yml stop_grace_period is longer).
const drainTimeout = 20 * time.Second

func main() {
	envcompat.Apply() // KINHERD_* over AIGW_*; the AIGW_* names keep working
	envcompat.Deprecated("aigw-mqtt-bridge", "kinherd-mqtt-bridge")
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(healthcheck(os.Args[2:]))
	}
	cfgPath := flag.String("config", envOr("AIGW_BRIDGE_CONFIG", "bridge.yaml"), "config file")
	check := flag.Bool("check", false, "validate the config and exit")
	showVersion := flag.Bool("version", false, "print the version")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}
	cfg, err := bridge.LoadConfig(*cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	var lvl slog.Level
	_ = lvl.UnmarshalText([]byte(cfg.LogLevel))
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: lvl}))
	b, err := bridge.New(cfg, version, log)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if *check {
		fmt.Println("config ok")
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log.Info("starting", "version", version, "hub", host(cfg.Hub.URL), "broker", host(cfg.MQTT.URL))
	if err := b.Run(ctx, drainTimeout); err != nil {
		log.Error("bridge stopped", "err", err.Error())
		os.Exit(1)
	}
}

// host logs only scheme and host of a URL, never a path, query or userinfo.
// healthcheck asks a running bridge's local health endpoint (the container HEALTHCHECK: the distroless image
// has no shell or curl). Exit 0 healthy, 1 not. Reads only health.listen from the config (no secrets).
func healthcheck(args []string) int {
	fs := flag.NewFlagSet("healthcheck", flag.ContinueOnError)
	cfgPath := fs.String("config", envOr("AIGW_BRIDGE_CONFIG", "bridge.yaml"), "config file (for health.listen)")
	addr := fs.String("addr", "", "health endpoint host:port (default: health.listen from the config)")
	timeout := fs.Duration("timeout", 3*time.Second, "")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	a := *addr
	if a == "" {
		var err error
		if a, err = bridge.HealthListen(*cfgPath); err != nil {
			fmt.Fprintln(os.Stderr, "healthcheck:", err)
			return 1
		}
	}
	if err := bridge.CheckHealth(a, *timeout); err != nil {
		fmt.Fprintln(os.Stderr, "healthcheck:", err)
		return 1
	}
	fmt.Println("ok")
	return 0
}

func host(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "?"
	}
	return u.Scheme + "://" + u.Host
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}
