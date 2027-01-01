// SPDX-License-Identifier: Apache-2.0

// Command server is the Kinherd hub, server edition: the phone hub's API plus an OpenAI-compatible API,
// virtual keys, outbound WebSocket model nodes, a compatibility registry and an admin dashboard. See docs/SERVER.md.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/envcompat"
	"kinherd.dev/hub/server/internal/lan"
	"kinherd.dev/hub/server/internal/server"
	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/seed"
)

// Set with -ldflags "-X main.version=… -X main.commit=…".
var (
	version = "dev"
	commit  = "unknown"
)

func main() {
	envcompat.Apply() // KINHERD_* over AIGW_*; the AIGW_* names keep working
	cfgPath := flag.String("config", os.Getenv("AIGW_CONFIG"), "YAML config file (env AIGW_CONFIG); empty = defaults + environment")
	health := flag.Bool("healthcheck", false, "probe the local /healthz and exit 0 if healthy (for Docker HEALTHCHECK)")
	showVersion := flag.Bool("version", false, "print version and exit")
	lanAddrs := flag.Bool("lan-addrs", false, "print the LAN addresses the hub would advertise on this machine and exit (a Swarm deployment runs it with host networking to fill AIGW_HOST_ADDRS); only the default-route interface's unless -lan-all")
	lanAll := flag.Bool("lan-all", false, "with -lan-addrs: every LAN interface, not only the one with the default route")
	flag.Parse()
	if *showVersion {
		fmt.Println(version, commit)
		return
	}
	if *lanAddrs {
		ifs, err := lan.SystemInterfaces()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if !*lanAll {
			ifs = lan.PreferDefault(ifs, lan.DefaultRouteInterfaces())
		}
		for _, a := range lan.Detect(ifs, lan.InContainer()) {
			fmt.Println(a)
		}
		return
	}
	cfg, err := config.Load(*cfgPath, os.Getenv)
	if *health {
		os.Exit(healthcheck(cfg))
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	setupLogging(cfg.Log.Level)
	for _, name := range config.UnknownEnv(cfg, os.Environ()) {
		slog.Warn("unknown environment variable, ignored: check its spelling (docs/SERVER.md, \"Options\")", "name", name)
	}
	if err := run(cfg); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func setupLogging(level string) {
	var l slog.Level
	_ = l.UnmarshalText([]byte(level))
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: l})))
}

// healthcheck GETs /healthz on the local listener; the image has no shell or curl.
func healthcheck(cfg config.Config) int {
	_, port, err := net.SplitHostPort(cfg.Listen)
	if err != nil || port == "" {
		port = "8080"
	}
	scheme := "http"
	client := &http.Client{Timeout: 3 * time.Second}
	if cfg.TLS.Cert != "" {
		scheme = "https"
		client.Transport = &http.Transport{TLSClientConfig: insecureLocalTLS()}
	}
	resp, err := client.Get(scheme + "://127.0.0.1:" + port + "/healthz")
	if err != nil {
		fmt.Fprintln(os.Stderr, "unhealthy:", err)
		return 1
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		fmt.Fprintln(os.Stderr, "unhealthy: HTTP", resp.StatusCode)
		return 1
	}
	return 0
}

// listenPort is the port of a listen address ("" or unparseable: 0).
func listenPort(addr string) int {
	_, p, err := net.SplitHostPort(addr)
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(p)
	return n
}

// pepper returns the configured pepper, or one kept in <dataDir>/pepper (created on first start).
func pepper(cfg config.Config) (string, error) {
	if cfg.KeyPepper != "" {
		return cfg.KeyPepper, nil
	}
	p := filepath.Join(cfg.DataDir, "pepper")
	if b, err := os.ReadFile(p); err == nil && len(strings.TrimSpace(string(b))) >= 32 {
		return strings.TrimSpace(string(b)), nil
	}
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	v := hex.EncodeToString(b[:])
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(p, []byte(v+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("writing %s: %w", p, err)
	}
	slog.Warn("no AIGW_KEY_PEPPER configured: generated one in the data directory; back it up, keys stop working without it", "file", p)
	return v, nil
}

func run(cfg config.Config) error {
	var err error
	if cfg.KeyPepper, err = pepper(cfg); err != nil {
		return err
	}
	if cfg.Hosted {
		slog.Info("hosted mode: sealed relay only, no plaintext OpenAI/Anthropic APIs, no LAN listener or mDNS, client IPs truncated",
			"auditDays", cfg.Audit.RetentionDays, "usageDays", cfg.Audit.UsageDays, "accountEventsDays", cfg.Audit.AccountEventsDays)
	}
	if cfg.AdminKey == "" {
		slog.Warn("no admin key configured (AIGW_ADMIN_KEY): the dashboard and /v1/admin are disabled")
	}
	dbPath := cfg.DBPath
	if dbPath == "" {
		dbPath = filepath.Join(cfg.DataDir, "hub.db")
	}
	st, err := store.Open(dbPath, cfg.Audit.JSONLPath)
	if err != nil {
		return err
	}
	defer st.Close()
	seedData := seed.Registry
	if cfg.SeedPath != "" {
		if seedData, err = os.ReadFile(cfg.SeedPath); err != nil {
			return fmt.Errorf("seed: %w", err)
		}
	}
	if applied, err := st.Seed(seedData); err != nil {
		return err
	} else if applied {
		slog.Info("compatibility registry seeded")
	}

	// LAN listener (zero-config: docs/NODE_PROTOCOL.md "LAN-first"). In auto mode a failure only costs the LAN
	// path; nodes keep using the public URL.
	var lanLn *lan.Listener
	lanPort := 0
	detectLAN := func() lanState { return detectLANState(cfg, lanPort) }
	if !cfg.LAN.ListenerOff() {
		pre := detectLAN() // addresses only (no port yet): auto mode binds exactly these
		lanLn, err = lan.Listen(cfg.LAN.Listen, cfg.LAN.ListenAuto(), pre.detected, pre.inContainer && len(pre.detected) == 0,
			filepath.Join(cfg.DataDir, "lan-tls", "port"))
		if err != nil {
			if !cfg.LAN.ListenAuto() {
				return fmt.Errorf("lan.listen: %w", err)
			}
			slog.Warn("no LAN listener; nodes use the public URL", "err", err)
			lanLn = nil
		}
	}
	if lanLn != nil {
		lanPort = lanLn.Port()
	}
	lanNow := detectLAN()
	if lanLn != nil {
		if cfg.LAN.Cert == "" {
			if cfg.LAN.Cert, cfg.LAN.Key, err = lanSelfSigned(cfg.DataDir, lanNow.urls); err != nil {
				lanLn.Close()
				return fmt.Errorf("lan: %w", err)
			}
		}
		if cfg.LAN.CertSha256 == "" {
			if cfg.LAN.CertSha256, err = certSHA256(cfg.LAN.Cert); err != nil {
				lanLn.Close()
				return fmt.Errorf("lan.cert: %w", err)
			}
		}
	}
	srv := server.New(cfg, st, server.Build{Version: version, Commit: commit})
	if len(cfg.LAN.URLs) == 0 && lanLn != nil {
		srv.SetLANURLs(lanNow.urls)
	}
	var mdnsAnn *lan.Announcer
	announce := func(st lanState) {
		if mdnsAnn == nil {
			return
		}
		if err := mdnsAnn.Update(lan.Announcement{Name: cfg.Name, CertSHA: cfg.LAN.CertSha256, PublicURL: cfg.PublicBase, Port: lanPort,
			Version: version, Addrs: st.mdnsAddrs, APIPort: listenPort(cfg.Listen), APITLS: cfg.TLS.Cert != ""}); err != nil {
			slog.Warn("mDNS announcement failed (nodes still find the hub through the addresses they remember and the public URL)", "err", err)
		}
	}
	if lanLn != nil && cfg.LAN.MDNS {
		mdnsAnn = &lan.Announcer{}
		defer mdnsAnn.Close()
		announce(lanNow)
	}
	t := cfg.Timeouts
	hs := &http.Server{
		Addr:              cfg.Listen,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: time.Duration(t.ReadHeaderSec) * time.Second,
		ReadTimeout:       time.Duration(t.ReadSec) * time.Second,
		WriteTimeout:      time.Duration(t.WriteSec) * time.Second,
		IdleTimeout:       time.Duration(t.IdleSec) * time.Second,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          slog.NewLogLogger(slog.Default().Handler(), slog.LevelWarn),
	}
	errc := make(chan error, 3)
	go func() {
		slog.Info("listening", "addr", cfg.Listen, "tls", cfg.TLS.Cert != "", "name", cfg.Name, "version", version, "commit", commit)
		var err error
		if cfg.TLS.Cert != "" {
			err = hs.ListenAndServeTLS(cfg.TLS.Cert, cfg.TLS.Key)
		} else {
			err = hs.ListenAndServe()
		}
		if !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()
	var ls *http.Server
	stopLAN := make(chan struct{})
	defer close(stopLAN)
	if lanLn != nil {
		first := lanNow
		ls = &http.Server{Handler: srv.LANHandler(), ReadHeaderTimeout: hs.ReadHeaderTimeout, ReadTimeout: hs.ReadTimeout,
			WriteTimeout: hs.WriteTimeout, IdleTimeout: hs.IdleTimeout, MaxHeaderBytes: hs.MaxHeaderBytes, ErrorLog: hs.ErrorLog}
		go func() {
			slog.Info("LAN listener (node endpoints only, TLS)", "addrs", lanLn.Addrs(), "urls", srv.LANEndpoints(),
				"certSha256", cfg.LAN.CertSha256, "fingerprint", lan.Fingerprint(cfg.LAN.CertSha256), "mdns", mdnsAnn != nil && len(first.mdnsAddrs) > 0)
			if first.note != "" {
				slog.Warn(first.note)
			}
			if err := ls.ServeTLS(lanLn, cfg.LAN.Cert, cfg.LAN.Key); !errors.Is(err, http.ErrServerClosed) {
				errc <- err
			}
		}()
		// Addresses change (DHCP, a new interface): re-detect every minute; nodes get the new list with their
		// next welcome, mDNS answers with it at once.
		go func() {
			tick := time.NewTicker(time.Minute)
			defer tick.Stop()
			for {
				select {
				case <-stopLAN:
					return
				case <-tick.C:
				}
				next := detectLAN()
				if slices.Equal(next.urls, lanNow.urls) && slices.Equal(next.mdnsAddrs, lanNow.mdnsAddrs) {
					continue
				}
				slog.Info("LAN addresses changed", "urls", next.urls)
				if cfg.LAN.ListenAuto() {
					if err := lanLn.AddAddrs(next.detected); err != nil {
						slog.Warn("LAN listener: binding a new address failed", "err", err)
					}
				}
				lanNow = next
				if len(cfg.LAN.URLs) == 0 {
					srv.SetLANURLs(next.urls)
				}
				announce(next)
			}
		}()
	}
	var ms *http.Server
	if cfg.MetricsAddr != "" {
		ms = &http.Server{Addr: cfg.MetricsAddr, Handler: srv.MetricsHandler(), ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second}
		go func() {
			slog.Info("metrics listening", "addr", cfg.MetricsAddr)
			if err := ms.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
				errc <- err
			}
		}()
	}
	stopPrune := make(chan struct{})
	go func() {
		tick := time.NewTicker(6 * time.Hour)
		defer tick.Stop()
		for {
			if n, err := st.PruneAudit(cfg.Audit.RetentionDays); err == nil && n > 0 {
				slog.Info("audit pruned", "rows", n, "retentionDays", cfg.Audit.RetentionDays)
			}
			if n, err := st.PruneUsage(cfg.Audit.UsageDays, time.Now()); err == nil && n > 0 {
				slog.Info("daily usage pruned", "rows", n, "retentionDays", cfg.Audit.UsageDays)
			}
			if n, err := st.PruneAccountEvents(cfg.Audit.AccountEventsDays, time.Now()); err == nil && n > 0 {
				slog.Info("account events pruned", "rows", n, "retentionDays", cfg.Audit.AccountEventsDays)
			}
			select {
			case <-stopPrune:
				return
			case <-tick.C:
			}
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	select {
	case s := <-sig:
		slog.Info("shutting down", "signal", s.String())
	case err := <-errc:
		return err
	}
	close(stopPrune)
	srv.Drain()
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(t.ShutdownSec)*time.Second)
	defer cancel()
	if err := hs.Shutdown(ctx); err != nil {
		slog.Warn("shutdown incomplete", "err", err)
	}
	if ms != nil {
		_ = ms.Shutdown(ctx)
	}
	if ls != nil {
		_ = ls.Shutdown(ctx)
	}
	slog.Info("stopped")
	return nil
}
