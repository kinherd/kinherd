// SPDX-License-Identifier: Apache-2.0

// Command fakenode is a stub model node for local testing: it connects to a hub over WebSocket
// (docs/NODE_PROTOCOL.md) and serves deterministic fake embeddings or labels.
//
//	fakenode -hub ws://localhost:8080 -token sk-aigw-… -models stub-embed:image-embedding,stub-text:text-embedding,stub-llm:chat
//
// With -seal it advertises a job key signed by a device key and proves that key (docs/E2E.md), so sealed runs
// reach it; -device-key keeps the device key in a file, so the node keeps its fingerprint across restarts and
// when it pairs with another hub (an imported account's device, docs/ACCOUNTS.md "Export and import").
package main

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"kinherd.dev/hub/server/internal/envcompat"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/sealing"
)

func main() {
	envcompat.Apply() // KINHERD_* over AIGW_*; the AIGW_* names keep working
	hub := flag.String("hub", envOr("AIGW_HUB", "ws://localhost:8080"), "hub base URL (ws://, wss://, http:// or https://)")
	token := flag.String("token", os.Getenv("AIGW_NODE_TOKEN"), "node key (env AIGW_NODE_TOKEN)")
	name := flag.String("name", "fakenode", "label sent in hello")
	models := flag.String("models", "stub-embed:image-embedding", "comma-separated id:task (image-embedding, text-embedding, image-classification, chat), or id:task:digest with the SHA-256 of the signed manifest it claims to run")
	dim := flag.Int("dim", 8, "embedding size")
	latency := flag.Duration("latency", 5*time.Millisecond, "simulated inference time")
	bench := flag.Bool("benchmark", true, "send a benchmark frame after connecting")
	once := flag.Bool("once", false, "do not reconnect")
	stream := flag.Bool("stream", true, "announce the chat-stream and cancel features (chat models stream their answers)")
	seal := flag.Bool("seal", false, "advertise a job key and prove a device key: sealed runs are opened and answered sealed")
	perBuyer := flag.Bool("per-buyer", false, "with -seal: announce seal-alias and per-buyer-keys and answer jobKeyFor with per-buyer keys (docs/E2E.md §3)")
	deviceKey := flag.String("device-key", os.Getenv("AIGW_DEVICE_KEY_FILE"), "file holding the device key (Ed25519 seed, hex), created with mode 0600 when missing; implies -seal (env AIGW_DEVICE_KEY_FILE)")
	flag.Parse()
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	if *token == "" {
		fmt.Fprintln(os.Stderr, "fakenode: -token (or AIGW_NODE_TOKEN) is required")
		os.Exit(2)
	}
	var ms []protocol.Model
	var br []protocol.BenchResult
	for _, spec := range strings.Split(*models, ",") {
		id, task, _ := strings.Cut(strings.TrimSpace(spec), ":")
		task, digest, _ := strings.Cut(task, ":")
		if task == "" {
			task = "image-embedding"
		}
		ms = append(ms, protocol.Model{ID: id, Version: "1", Task: task, Backend: "stub-cpu", State: "loaded", ManifestSHA256: digest})
		p50 := float64(latency.Microseconds()) / 1000
		br = append(br, protocol.BenchResult{Model: id, Version: "1", Backend: "stub-cpu", Status: "works", P50MS: &p50, Notes: "fakenode stub"})
	}
	if !*bench {
		br = nil
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	o := fakenode.Options{HubURL: *hub, Token: *token, Name: *name, Models: ms, Dim: *dim, Latency: *latency, Benchmark: br}
	if *stream {
		o.Features = []string{protocol.FeatureChatStream, protocol.FeatureCancel}
	}
	if *seal || *deviceKey != "" {
		jk, err := ecdh.X25519().GenerateKey(rand.Reader)
		if err != nil {
			slog.Error("fakenode: job key", "err", err)
			os.Exit(1)
		}
		o.JobKey = jk
		if *perBuyer {
			o.PerBuyer = true
			o.Features = append(o.Features, protocol.FeatureSealAlias, protocol.FeaturePerBuyerKeys)
		}
		if *deviceKey != "" {
			k, created, err := loadDeviceKey(*deviceKey)
			if err != nil {
				fmt.Fprintln(os.Stderr, "fakenode:", err)
				os.Exit(2)
			}
			o.DeviceKey = k
			slog.Info("device key", "file", *deviceKey, "created", created, "fingerprint", sealing.Short(deviceFingerprint(k)))
		}
	}
	if *once {
		if err := fakenode.Run(ctx, o); err != nil {
			slog.Error("fakenode", "err", err)
			os.Exit(1)
		}
		return
	}
	fakenode.RunForever(ctx, o)
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}
