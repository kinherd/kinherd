// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/store"
)

// A second hub on the data directory and the address of one that runs ends before it touches anything of the first: the
// credits held for a running request stay held, and the LAN port the first one keeps for its devices is not replaced.
func TestSecondHubOnTheSameData(t *testing.T) {
	term := make(chan os.Signal, 1) // without it the signal that stops the hub below could end the test
	signal.Notify(term, syscall.SIGTERM)
	defer signal.Stop(term)
	for _, c := range []struct {
		name string
		tls  bool
	}{{"http", false}, {"https", true}} {
		t.Run(c.name, func(t *testing.T) {
			free, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			free.Close()
			cfg := config.Default()
			cfg.Listen, cfg.DataDir, cfg.LAN.Listen, cfg.LAN.MDNS = free.Addr().String(), t.TempDir(), "off", false
			if c.tls {
				if cfg.TLS.Cert, cfg.TLS.Key, err = lanSelfSigned(t.TempDir(), []string{"wss://127.0.0.1"}); err != nil {
					t.Fatal(err)
				}
			}
			ended := make(chan error, 1)
			go func() { ended <- run(cfg) }()
			defer func() {
				for end := time.After(20 * time.Second); ; {
					_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
					select {
					case err := <-ended:
						if err != nil {
							t.Errorf("the first hub: %v", err)
						}
						return
					case <-end:
						t.Error("the first hub does not stop")
						return
					case <-time.After(100 * time.Millisecond):
					}
				}
			}()
			for end := time.Now().Add(20 * time.Second); healthcheck(cfg) != 0; time.Sleep(20 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatal("the first hub does not answer")
				}
			}

			st := testStore(t, cfg.DataDir)
			buyer, err := st.CreateOwner("alice")
			if err != nil {
				t.Fatal(err)
			}
			if err := st.Grant(buyer.ID, 100, "g", ""); err != nil {
				t.Fatal(err)
			}
			if _, err := st.Reserve(store.HoldRequest{Ref: "run", Buyer: buyer.ID, Model: "m", Source: "relay", Amount: 10, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
				t.Fatal(err)
			}
			time.Sleep(5 * time.Millisecond) // the hold is older than the second hub

			second := cfg
			second.LAN.Listen = "auto"
			if err := run(second); !errors.Is(err, syscall.EADDRINUSE) {
				t.Errorf("the second hub: %v", err)
			}
			if h, err := st.HoldByRef("run"); err != nil || h.State != "held" {
				t.Errorf("the credits of the running request: %q, %v", h.State, err)
			}
			if _, err := os.Stat(filepath.Join(cfg.DataDir, "lan-tls")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the second hub wrote the LAN port and certificate: %v", err)
			}
			if healthcheck(cfg) != 0 {
				t.Error("the first hub no longer answers")
			}
		})
	}
}
