// SPDX-License-Identifier: Apache-2.0

// Command server is the Kinherd hub, server edition: the phone hub's API plus an OpenAI-compatible API,
// virtual keys, outbound WebSocket model nodes, a compatibility registry and an admin dashboard. See docs/SERVER.md.
package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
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

// healthAddr is where the hub that listens on listen answers this machine: the address it is bound to, else loopback.
func healthAddr(listen string) string {
	host, port, err := net.SplitHostPort(listen)
	if err != nil || port == "" {
		port = "8080"
	}
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

// healthcheck GETs /healthz on the local listener; the image has no shell or curl.
func healthcheck(cfg config.Config) int {
	scheme := "http"
	client := &http.Client{Timeout: 3 * time.Second}
	if cfg.TLS.Cert != "" {
		scheme = "https"
		client.Transport = &http.Transport{TLSClientConfig: insecureLocalTLS()}
	}
	resp, err := client.Get((&url.URL{Scheme: scheme, Host: healthAddr(cfg.Listen), Path: "/healthz"}).String())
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

// dbPath is the hub's database file.
func dbPath(cfg config.Config) string {
	if cfg.DBPath != "" {
		return cfg.DBPath
	}
	return filepath.Join(cfg.DataDir, "hub.db")
}

// pepper returns the configured pepper, or the one kept in <dataDir>/pepper. Only a new hub gets a new pepper: every
// stored key and node token was hashed with the old one, so a file that is there but cannot be used stops the start and is
// left as it is, and so does a missing one when st holds keys.
func pepper(cfg config.Config, st *store.Store) (string, error) {
	if cfg.KeyPepper != "" {
		return cfg.KeyPepper, nil
	}
	p := filepath.Join(cfg.DataDir, "pepper")
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		has, err := st.HasKeys()
		if err != nil {
			return "", fmt.Errorf("the pepper file %s is missing, and the database does not say whether it holds keys: %w", p, err)
		}
		if has {
			return "", fmt.Errorf("the pepper file %s is missing, and the API keys and node tokens in %s work only with it, so the hub makes no "+
				"new one. It belongs to your backup: put it back, or set AIGW_KEY_PEPPER again if you chose the pepper yourself "+
				"(docs/SERVER.md, \"Backup and restore\"). A new hub starts with an empty data directory. %s", p, dbPath(cfg), ownPepper)
		}
		return newPepper(p)
	}
	if err == nil {
		v := strings.TrimSpace(string(b))
		n := len(strings.Trim(v, "\x00")) // a crash can leave zero bytes where the text was
		if n >= 32 {
			return v, nil
		}
		err = fmt.Errorf("%s holds %d characters, a pepper has at least 32", p, n)
	}
	return "", fmt.Errorf("the pepper file cannot be used: %w. Every API key and node token depends on it, so the hub makes no new one: "+
		"make it readable or put it back from your backup (docs/SERVER.md, \"Backup and restore\"). %s", err, ownPepper)
}

// ownPepper is the way on for a hub whose pepper is lost.
const ownPepper = "To keep this hub without a backup, write a new pepper into that file yourself (openssl rand -hex 32): " +
	"every key and node token then has to be made again"

// newPepper makes a pepper and keeps it in the new file p.
func newPepper(p string) (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	v := hex.EncodeToString(b[:])
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return "", err
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	_, err = f.WriteString(v + "\n")
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		os.Remove(p) // the next start would take it for a damaged one
		return "", fmt.Errorf("writing %s: %w", p, err)
	}
	slog.Warn("no AIGW_KEY_PEPPER configured: generated one in the data directory; back it up, keys stop working without it", "file", p)
	return v, nil
}

// warnAdminKey says when the hub starts without an admin key, and why a configured key file gave none: config.Load
// passes over a file it cannot use.
func warnAdminKey(cfg config.Config, env func(string) string) {
	var why []any
	if file := env("AIGW_ADMIN_KEY_FILE"); file != "" && env("AIGW_ADMIN_KEY") == "" {
		if reason := noSecret(file); reason != "" {
			why = []any{"file", file, "reason", reason}
		}
	}
	if cfg.AdminKey == "" {
		slog.Warn("no admin key configured (AIGW_ADMIN_KEY): the dashboard and /v1/admin are disabled", why...)
	} else if why != nil {
		slog.Warn("the file AIGW_ADMIN_KEY_FILE names cannot be used: the admin key is the one in the config file", why...)
	}
}

// noSecret is the reason why file holds no secret, "" when it does.
func noSecret(file string) string {
	fi, err := os.Stat(file)
	if err == nil && !fi.Mode().IsRegular() && !fi.IsDir() {
		return "" // a pipe gives its content only once, and config.Load has read it
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return err.Error()
	}
	if strings.TrimSpace(string(b)) == "" {
		return "the file is empty"
	}
	return ""
}

func run(cfg config.Config) error {
	st, err := store.Open(dbPath(cfg), cfg.Audit.JSONLPath)
	if err != nil {
		return err
	}
	defer st.Close()
	if cfg.KeyPepper, err = pepper(cfg, st); err != nil {
		return err
	}
	if cfg.Hosted {
		slog.Info("hosted mode: sealed relay only, no plaintext OpenAI/Anthropic APIs, no LAN listener or mDNS, client IPs truncated",
			"auditDays", cfg.Audit.RetentionDays, "usageDays", cfg.Audit.UsageDays, "accountEventsDays", cfg.Audit.AccountEventsDays)
	}
	warnAdminKey(cfg, os.Getenv)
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

	// The main listener is open before anything is done that only the one hub of a data directory may do: server.New gives
	// back the credits held for the runs of a hub that is gone, and the LAN listener keeps its port in a file. A second hub
	// started by mistake ends here. Connections wait until the handler is there.
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	defer ln.Close()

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
		Handler:           srv.Handler(),
		ReadHeaderTimeout: time.Duration(t.ReadHeaderSec) * time.Second,
		ReadTimeout:       time.Duration(t.ReadSec) * time.Second,
		WriteTimeout:      time.Duration(t.WriteSec) * time.Second,
		IdleTimeout:       time.Duration(t.IdleSec) * time.Second,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          slog.NewLogLogger(slog.Default().Handler(), slog.LevelWarn),
	}
	servers := []*http.Server{hs} // what Stop shuts down
	errc := make(chan error, 3)
	go func() {
		slog.Info("listening", "addr", cfg.Listen, "tls", cfg.TLS.Cert != "", "name", cfg.Name, "version", version, "commit", commit)
		var err error
		if cfg.TLS.Cert != "" {
			err = hs.ServeTLS(ln, cfg.TLS.Cert, cfg.TLS.Key)
		} else {
			err = hs.Serve(ln)
		}
		if !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()
	stopLAN := make(chan struct{})
	defer close(stopLAN)
	if lanLn != nil {
		first := lanNow
		ls := &http.Server{Handler: srv.LANHandler(), ReadHeaderTimeout: hs.ReadHeaderTimeout, ReadTimeout: hs.ReadTimeout,
			WriteTimeout: hs.WriteTimeout, IdleTimeout: hs.IdleTimeout, MaxHeaderBytes: hs.MaxHeaderBytes, ErrorLog: hs.ErrorLog}
		servers = append(servers, ls)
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
	if cfg.MetricsAddr != "" {
		ms := &http.Server{Addr: cfg.MetricsAddr, Handler: srv.MetricsHandler(), ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second}
		servers = append(servers, ms)
		go func() {
			slog.Info("metrics listening", "addr", cfg.MetricsAddr)
			if err := ms.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
				errc <- err
			}
		}()
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	select {
	case s := <-sig:
		slog.Info("shutting down", "signal", s.String())
	case err := <-errc:
		srv.Stop(0, servers...)
		return err
	}
	srv.Stop(time.Duration(t.ShutdownSec)*time.Second, servers...)
	slog.Info("stopped")
	return nil
}
