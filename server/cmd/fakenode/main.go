// SPDX-License-Identifier: Apache-2.0

// Command fakenode is a stub model node for local testing: it connects to a hub over WebSocket
// (docs/NODE_PROTOCOL.md) and serves deterministic fake embeddings or labels.
//
//	fakenode -hub ws://localhost:8080 -token sk-aigw-… -models stub-embed:image-embedding,stub-text:text-embedding,stub-llm:chat
package main

import (
	"context"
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
)

func main() {
	envcompat.Apply() // KINHERD_* over AIGW_*; the AIGW_* names keep working
	hub := flag.String("hub", envOr("AIGW_HUB", "ws://localhost:8080"), "hub base URL (ws://, wss://, http:// or https://)")
	token := flag.String("token", os.Getenv("AIGW_NODE_TOKEN"), "node key (env AIGW_NODE_TOKEN)")
	name := flag.String("name", "fakenode", "label sent in hello")
	models := flag.String("models", "stub-embed:image-embedding", "comma-separated id:task (image-embedding, text-embedding, image-classification, chat)")
	dim := flag.Int("dim", 8, "embedding size")
	latency := flag.Duration("latency", 5*time.Millisecond, "simulated inference time")
	bench := flag.Bool("benchmark", true, "send a benchmark frame after connecting")
	once := flag.Bool("once", false, "do not reconnect")
	stream := flag.Bool("stream", true, "announce the chat-stream and cancel features (chat models stream their answers)")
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
		if task == "" {
			task = "image-embedding"
		}
		ms = append(ms, protocol.Model{ID: id, Version: "1", Task: task, Backend: "stub-cpu", State: "loaded"})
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
