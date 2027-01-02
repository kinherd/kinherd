// SPDX-License-Identifier: Apache-2.0

// Command kinherd-node is the Linux model node of the AI gateway (node-linux/README.md):
//
//	kinherd-node probe            print the hardware probe (docs/DEVICE_PROBE.md); works before pairing
//	kinherd-node pair [HUB]       pair with a hub (device authorization: shows a code to approve); without HUB
//	                           it looks for hubs on the local network (mDNS) and asks which one
//	kinherd-node install          install and start the service (systemd user unit; launchd agent on macOS)
//	kinherd-node up               add the chat models it finds, (re)start the service, wait until the node is online
//	kinherd-node run              serve jobs (the service runs this)
//	kinherd-node status           what the node is doing, and why
//	kinherd-node gates            check a chat model with the recipe gates and print a proof record
//	kinherd-node pin              show the chat models' pinned digests; --reset pins them again
//	kinherd-node uninstall        stop, remove the service and every file the node wrote
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	goruntime "runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/discover"
	"kinherd.dev/hub/node-linux/internal/envcompat"
	"kinherd.dev/hub/node-linux/internal/guest"
	"kinherd.dev/hub/node-linux/internal/hub"
	"kinherd.dev/hub/node-linux/internal/jobkey"
	"kinherd.dev/hub/node-linux/internal/llm"
	"kinherd.dev/hub/node-linux/internal/node"
	"kinherd.dev/hub/node-linux/internal/pkg"
	"kinherd.dev/hub/node-linux/internal/probe"
	"kinherd.dev/hub/node-linux/internal/runtime"
	"kinherd.dev/hub/node-linux/internal/sealing"
	"kinherd.dev/hub/node-linux/internal/setup"
	"kinherd.dev/hub/node-linux/internal/trust"
	"kinherd.dev/hub/node-linux/internal/update"
)

// Version is set at build time (-ldflags "-X main.Version=…").
var Version = "0.1.0"

const agentName = "aigw-node-linux"

func usage() {
	fmt.Fprintf(os.Stderr, `kinherd-node %s — model node for Kinherd on Linux and macOS (aigw-node, the old name, still works)

usage: kinherd-node <command> [flags]

Set up a node in three commands:  kinherd-node pair [HUB]  ·  kinherd-node install  ·  kinherd-node up

  pair [HUB]       pair with a hub (device authorization flow, or --code); safe to repeat
  install          install and start the service (systemd user unit; launchd agent on macOS); install-service is the old name
  up               add the llama-server chat models it finds (--yes, --model FILE.gguf), restart the service,
                   wait until the hub has the node online and print what it serves
  probe            print this machine's hardware probe as JSON (no pairing needed)
  run              serve jobs from the hub (what the service runs)
  status           show pairing, policy (serving / paused and why), models, jobs
  uninstall        stop and remove the service and all of the node's files
  reset            forget the pairing (token and hub pin) on this machine and remove its key on the hub; unpair does
                   the same
  update           install the hub's newer version now (--check: only look; --rollback: back to the version before;
                   --unblock: allow versions again that failed here); on a Mac it shows the line that installs it
  gates            run the six chat recipe gates against an OpenAI-compatible endpoint, print the proof record
  pin              show the chat models' pinned file digests (pin --reset [ID]: pin the files as they are now)
  verify-sums      check a release's SHA256SUMS.sig with this node's publisher keys (install.sh uses it)
  version          print the version

"kinherd-node <command> -h" shows the flags of a command.
`, Version)
}

func main() {
	envcompat.Apply() // KINHERD_* over AIGW_*; the AIGW_* names keep working
	if len(os.Args) > 1 && os.Args[1] != "run" && os.Args[1] != "version" && os.Args[1] != "verify-sums" {
		envcompat.Deprecated("aigw-node", "kinherd-node") // the installer keeps aigw-node as a link to kinherd-node
	}
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	if os.Geteuid() == 0 && os.Args[1] != "probe" && os.Args[1] != "version" && os.Getenv("AIGW_NODE_ALLOW_ROOT") == "" {
		fmt.Fprintln(os.Stderr, "kinherd-node does not need root and refuses to run as root; run it as your own user")
		os.Exit(1)
	}
	var err error
	switch os.Args[1] {
	case "probe":
		err = cmdProbe(os.Args[2:])
	case "pair":
		err = cmdPair(os.Args[2:])
	case "run":
		err = cmdRun(os.Args[2:])
	case "status":
		err = cmdStatus(os.Args[2:])
	case "install", "install-service":
		err = cmdInstall(os.Args[2:])
	case "up":
		err = cmdUp(os.Args[2:])
	case "uninstall":
		err = cmdUninstall(os.Args[2:])
	case "reset", "unpair":
		err = cmdReset(os.Args[2:])
	case "update":
		err = cmdUpdate(os.Args[2:])
	case "verify-sums":
		err = cmdVerifySums(os.Args[2:])
	case "gates":
		err = cmdGates(os.Args[2:])
	case "llm-exec": // inside llama-server's sandbox: OOM score, Landlock, then llama-server (docs/LLM.md, "Sandbox")
		llm.ExecMain(os.Args[2:])
	case "pin":
		err = cmdPin(os.Args[2:])
	case "version", "--version", "-v":
		fmt.Println(Version)
	case "help", "-h", "--help":
		usage()
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "kinherd-node:", err)
		os.Exit(1)
	}
}

func paths() config.Paths {
	p, err := config.DefaultPaths()
	if err != nil {
		fmt.Fprintln(os.Stderr, "kinherd-node: cannot find the home directory:", err)
		os.Exit(1)
	}
	return p
}

// ---- probe ----

// probeCachePath is data/probe.json: the last full probe including benchmarks.
func probeCachePath(p config.Paths) string { return filepath.Join(p.Data, "probe.json") }

func collect(ctx context.Context, p config.Paths, s config.Settings, bench time.Duration) probe.Probe {
	_ = os.MkdirAll(p.Data, 0o700)
	if s.TFLiteLibrary != "" {
		_, _ = runtime.Load(s.TFLiteLibrary)
	}
	o := probe.Options{AgentName: agentName, AgentVersion: Version, TFLite: runtime.ProbeAPI}
	if bench > 0 {
		o.Bench = &probe.BenchOptions{Budget: bench, Threads: s.Threads, Runtimes: runtime.Bencher(p.Cache(), s.Threads)}
	}
	return probe.Collect(ctx, probe.LiveEnv(p.Data), o)
}

func cmdProbe(args []string) error {
	fs := flag.NewFlagSet("probe", flag.ExitOnError)
	bench := fs.Duration("bench", 30*time.Second, "micro-benchmark budget (0 skips the benchmarks)")
	summary := fs.Bool("summary", false, "print a short human-readable summary instead of JSON")
	facts := fs.Bool("facts", false, "print the hello device facts (what recipes match on) instead")
	out := fs.String("o", "", "also write the JSON to this file")
	fs.Parse(args)
	p := paths()
	s, _ := config.LoadSettings(p)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *bench > 0 {
		guest.LowerPriority()
		fmt.Fprintf(os.Stderr, "probing (benchmarks up to %s)…\n", *bench)
	}
	pr := collect(ctx, p, s, *bench)
	if pr.Bench != nil {
		_ = config.WriteJSON(probeCachePath(p), pr)
	}
	switch {
	case *summary:
		fmt.Print(probe.Summary(pr))
		return nil
	case *facts:
		return printJSON(os.Stdout, probe.DeviceFacts(pr, []string{"cpu"}))
	}
	if *out != "" {
		if err := config.WriteJSON(*out, pr); err != nil {
			return err
		}
	}
	return printJSON(os.Stdout, pr)
}

func printJSON(w io.Writer, v any) error {
	e := json.NewEncoder(w)
	e.SetIndent("", "  ")
	e.SetEscapeHTML(false)
	return e.Encode(v)
}

// ---- pair ----

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

func cmdPair(args []string) error {
	fs := flag.NewFlagSet("pair", flag.ExitOnError)
	hubURL := fs.String("hub", "", "hub base URL, e.g. https://ai.example.org or http://192.168.1.10:8095 (default: find the hub on this network)")
	fpFlag := fs.String("fingerprint", "", "pick the discovered hub whose LAN certificate has this full SHA-256 (64 hex digits, the dashboard's Add device page shows it) without asking")
	code := fs.String("code", "", "pairing code from the dashboard (Add device); without it the device flow is used")
	payload := fs.String("payload", "", "the pairing QR payload JSON (hub, code, publishers, hubCertSha256)")
	var pubs multi
	fs.Var(&pubs, "publisher", "trusted publisher keyId learned out of band (repeatable; the dashboard's Recipes page lists them)")
	cert := fs.String("cert-sha256", "", "pin the hub's TLS certificate (SHA-256 of the DER, hex) for a self-signed hub")
	name := fs.String("name", "", "node name to suggest to the hub (default: the machine model)")
	trustOffered := fs.Bool("trust-offered-keys", false, "trust the publisher keys the hub offers without out-of-band confirmation")
	again := fs.Bool("again", false, "pair again although this machine is already paired with that hub (a new node token)")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "usage: kinherd-node pair [HUB] [flags]   (HUB: https://ai.example.org, a bare host name means https://; without it the node looks for a hub on this network)")
		fs.PrintDefaults()
	}
	fs.Parse(args)
	if fs.NArg() > 0 { // kinherd-node pair HUB [flags]
		pos := fs.Arg(0)
		fs.Parse(fs.Args()[1:])
		if fs.NArg() > 0 {
			return fmt.Errorf("unexpected argument %q", fs.Arg(0))
		}
		if *hubURL != "" && *hubURL != pos {
			return errors.New("give the hub once: as the argument or with --hub")
		}
		*hubURL = pos
	}
	*hubURL = hubArg(*hubURL)

	p := paths()
	s, err := config.LoadSettings(p)
	if err != nil {
		return err
	}
	if old, err := config.LoadCredentials(p); err != nil {
		return err
	} else if old != nil && !*again && *payload == "" && (*hubURL == "" || pairedWith(old, *hubURL)) {
		// idempotent: a second `pair` (or the installer run again) keeps the pairing it has
		fmt.Printf("Already paired with %s as %q (%s).\n", old.HubName, old.NodeName, old.Hub)
		if err := publishersAdded(p, old, pubs); err != nil {
			return err
		}
		fmt.Printf("`%s` pairs anew with the same hub; `kinherd-node reset` forgets the pairing.\n", pairAgain(old))
		fmt.Println("Next: kinherd-node install   then   kinherd-node up")
		return nil
	}
	if *payload != "" {
		pl, err := hub.ParsePayload(*payload)
		if err != nil {
			return err
		}
		*hubURL = pl.Hub
		if *code == "" {
			*code = pl.Code
		}
		pubs = append(pubs, pl.Publishers...)
		if *cert == "" {
			*cert = pl.HubCertSHA256
		}
	}
	var found *discover.Hub
	if *hubURL == "" {
		h, err := discoverHub(*fpFlag)
		if err != nil {
			return err
		}
		// pair over the hub's LAN listener, pinned to the fingerprint the user confirmed: an impostor announcing
		// the same fingerprint cannot complete this TLS handshake
		if err := discover.CheckPin(*cert, h); err != nil {
			return err
		}
		found, *hubURL, *cert = &h, h.PairURL(), h.CertSHA256
	}
	if hub.Origin(*hubURL) == "" {
		return errors.New("--hub https://<hub> is required")
	}
	if !strings.HasPrefix(*hubURL, "http://") && !strings.HasPrefix(*hubURL, "https://") {
		return errors.New("--hub must be an http:// or https:// URL")
	}
	*hubURL = strings.TrimRight(*hubURL, "/")
	old, err := config.LoadCredentials(p)
	if err != nil {
		return err
	}
	var oldPin *hub.Pin
	if old != nil {
		oldPin = &old.Pin
		if err := oldPin.CheckRepoint(*hubURL, *cert); err != nil {
			return err
		}
		if old.Pin.CertSHA256 != "" {
			*cert = old.Pin.CertSHA256
		}
	}

	pr := collect(context.Background(), p, s, 0)
	facts := probe.DeviceFacts(pr, []string{"cpu"})
	if *name == "" {
		*name = s.Name
	}
	if *name == "" {
		*name = facts.Model
	}
	ctx, stop := untilStopped()
	defer stop()
	pairer := &hub.Pairer{HTTP: hub.HTTPClient(*cert, 30*time.Second), Hub: *hubURL}
	var r *hub.PairResult
	if *code != "" {
		fmt.Fprintf(os.Stderr, "pairing with %s using a code…\n", *hubURL)
		r, err = pairer.PairCode(ctx, *code, *name, facts)
	} else {
		var a *hub.DeviceAuth
		a, err = pairer.StartDevice(ctx, *name, facts)
		if err != nil {
			return fmt.Errorf("starting device authorization: %w", err)
		}
		fmt.Printf("\n  Approve this device on the hub:\n\n      code  %s\n      at    %s\n\n", hub.FormatUserCode(a.UserCode), a.VerificationURL)
		if a.VerificationURLComplete != "" {
			fmt.Printf("  (or open %s)\n", a.VerificationURLComplete)
		}
		fmt.Printf("  The hub will show: %s %s, %s, %s, %d MB RAM\n\n", facts.Manufacturer, facts.Model, facts.SoC, facts.OS, facts.RAMMB)
		fmt.Printf("  Waiting (expires in %d min; Ctrl-C to stop)…\n", a.ExpiresIn/60)
		r, err = pairer.PollDevice(ctx, a, nil)
	}
	if err != nil {
		return err
	}
	if found != nil && oldPin == nil {
		// The answer came over the pinned connection, so it is the confirmed hub speaking: it may send the node to
		// its public URL (wss:// only, checked against the system trust store) instead of the LAN address.
		if err := hub.CheckDiscoveredAnswer(*hubURL, r.WSURL); err != nil {
			return err
		}
	} else if err := hub.CheckAnswer(oldPin, *hubURL, r.WSURL); err != nil {
		return err
	}

	acc, unconfirmed, missing := hub.SelectPublishers(r.Publishers, pubs)
	verified := len(pubs) > 0 && len(acc) > 0
	if len(unconfirmed) > 0 && (*trustOffered || (len(pubs) == 0 && confirmKeys(unconfirmed))) {
		acc = append(acc, unconfirmed...)
		verified = true
	}
	pin := hub.Pin{Pair: hub.Origin(*hubURL), Link: hub.Origin(r.WSURL), CertSHA256: strings.ToLower(*cert)}
	var lanEps []hub.Endpoint
	if found != nil {
		if pin.Link != pin.Pair {
			pin.CertSHA256 = "" // the LAN certificate pin is for the LAN endpoints; the public link uses the system trust store
		}
		lanEps = found.LANEndpoints() // pinned to the certificate the pairing just proved; the next welcome replaces them
	}
	if oldPin != nil {
		pin = *oldPin
	}
	creds := &config.Credentials{Hub: *hubURL, WSURL: r.WSURL, HubName: r.HubName, NodeName: r.Name, Token: r.NodeToken, Pin: pin,
		Publishers: acc, KeysVerified: verified, Pending: r.Pending, PairedAt: time.Now().UTC().Format(time.RFC3339), LAN: lanEps}
	if err := config.SaveCredentials(p, creds); err != nil {
		return fmt.Errorf("saving the node token: %w", err)
	}
	node.RemoveTrust(p) // a new pairing starts over from the keys pinned now
	if len(acc) > 0 && len(r.TrustUpdates) > 0 {
		if st, changed, err := node.ApplyTrust(p, creds, r.TrustUpdates, time.Now(), slog.New(slog.NewTextHandler(os.Stderr, nil))); err != nil {
			if old != nil {
				fmt.Println(removeOldKey(ctx, p, old))
			}
			return err
		} else if changed {
			acc = st.Keys
			fmt.Printf("Applied the hub's trust updates up to serial %d.\n", st.Serial)
		}
	}
	if _, err := os.Stat(filepath.Join(p.Config, "config.json")); errors.Is(err, os.ErrNotExist) {
		_ = config.SaveSettings(p, s)
	}
	fmt.Printf("Paired with %s as %q (%s). Token saved to %s (mode 600).\n", r.HubName, r.Name, r.WSURL, filepath.Join(p.Config, "credentials.json"))
	if r.Pending {
		fmt.Println("The node is pending: approve it on the hub's Nodes page.")
	}
	switch {
	case len(acc) > 0:
		var ids []string
		for _, k := range acc {
			ids = append(ids, k.KeyID)
		}
		fmt.Printf("Trusting publisher key(s) %s; recipes are applied automatically.\n", strings.Join(ids, ", "))
	default:
		fmt.Printf("No publisher key is trusted: signed packages and recipes are refused. To trust one, run `%s --publisher <keyId>` "+
			"(the Recipes page of the hub's dashboard lists the keys); the hub must then approve this machine again, as a new node.\n", pairAgain(creds))
	}
	if len(missing) > 0 {
		fmt.Printf("The hub did not offer publisher key(s) %s.\n", strings.Join(missing, ", "))
	}
	if st, ok := runningNode(p); ok {
		fmt.Println(restartNote(st, "restarts with the new pairing"))
	}
	if old != nil {
		fmt.Println(removeOldKey(ctx, p, old))
	}
	fmt.Println("Next: kinherd-node install   (the service)   then   kinherd-node up   (chat models, wait until online)")
	fmt.Println("Without the service: " + runByHand)
	return nil
}

// restartNote says what a node that is already running does after `pair` or `reset`: by itself (node.WatchPairing), or
// only after a restart when it is another version, which may not look at the pairing.
func restartNote(st node.Status, does string) string {
	if st.Version != Version {
		return fmt.Sprintf("The running node (pid %d) is version %s: restart it now (the service: %s).", st.PID, st.Version, restartCommand())
	}
	return fmt.Sprintf("The running node (pid %d) finishes its jobs and %s. Jobs that still run after half a minute end when the hub removes the old key.", st.PID, does)
}

// hubAddress is where a person reaches the hub of c: the public address when the node found the hub on the LAN and was
// sent there.
func hubAddress(c *config.Credentials) string {
	if c.Pin.Pair != c.Pin.Link {
		return c.Pin.Link
	}
	return c.Hub
}

// pairAgain is the command that pairs anew with the hub of c, with the certificate pin when there is one.
func pairAgain(c *config.Credentials) string {
	cmd := "kinherd-node pair " + hubAddress(c)
	if c.Pin.CertSHA256 != "" {
		cmd += " --cert-sha256 " + c.Pin.CertSHA256
	}
	return cmd + " --again"
}

// publishersAdded is an error when wanted names a publisher key this paired node does not trust. An existing pairing
// never gains a key; the error names the command for a new one, which starts over from the keys it names.
func publishersAdded(p config.Paths, c *config.Credentials, wanted []string) error {
	cmd := pairAgain(c)
	trusted := map[string]bool{}
	for _, k := range node.LoadTrust(p, c, slog.New(slog.NewTextHandler(io.Discard, nil))).Keys {
		trusted[strings.ToLower(k.KeyID)] = true
		cmd += " --publisher " + k.KeyID
	}
	var missing []string
	for _, w := range wanted {
		if !trusted[strings.ToLower(w)] {
			missing = append(missing, w)
			cmd += " --publisher " + w
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("publisher key(s) %s are not trusted here and were not added; run `%s`, the hub must then approve this machine again, as a new node",
		strings.Join(missing, ", "), cmd)
}

// pairedWith reports whether creds are a pairing with the hub at url (the address it was paired at, or its node
// link's).
func pairedWith(c *config.Credentials, url string) bool {
	o := hub.Origin(url)
	return o != "" && (o == hub.Origin(c.Hub) || o == hub.Origin(c.WSURL) || o == c.Pin.Pair || o == c.Pin.Link)
}

// hubArg turns the hub argument into a base URL: a bare host name (ai.example.org, ai.example.org:8443) means
// https://; http:// and https:// URLs are kept.
func hubArg(h string) string {
	h = strings.TrimSpace(h)
	if h == "" || strings.Contains(h, "://") {
		return h
	}
	return "https://" + h
}

// discoverHub looks for hubs on the local network (mDNS _aigw._tcp) and returns the chosen one's pairing URL. An
// announcement proves nothing, so the user picks the hub by name and fingerprint (compared with the dashboard's
// Add device page), on the terminal or with --fingerprint; nothing is trusted automatically: the pairing code or
// the admin's approval still decides, and the public URL's certificate is checked as usual.
// discoverHub looks for hubs on the local network (mDNS _aigw._tcp). An announcement proves nothing, so the user
// picks the hub by fingerprint (compared with the dashboard's Add device page), on the terminal or with
// --fingerprint (the full SHA-256); the caller then pairs over TLS pinned to that certificate, and the pairing
// code or the admin's approval still decides.
func discoverHub(wantFP string) (discover.Hub, error) {
	fmt.Fprintln(os.Stderr, "looking for hubs on this network (mDNS)…")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hubs, err := discover.MDNS(ctx, 3*time.Second)
	if len(hubs) == 0 {
		msg := "no hub found on this network (mDNS does not cross VLANs or reach a hub in a bridge-networked container); name it: --hub https://<hub>"
		if err != nil {
			msg += " (" + err.Error() + ")"
		}
		return discover.Hub{}, errors.New(msg)
	}
	if wantFP != "" {
		w, err := discover.FullFingerprint(wantFP)
		if err != nil {
			return discover.Hub{}, err
		}
		for _, h := range hubs {
			if h.CertSHA256 == w {
				fmt.Fprintf(os.Stderr, "found %s\n", h)
				return h, nil
			}
		}
		return discover.Hub{}, fmt.Errorf("no hub with that certificate SHA-256 on this network")
	}
	if st, err := os.Stdin.Stat(); err != nil || st.Mode()&os.ModeCharDevice == 0 {
		for _, h := range hubs {
			fmt.Fprintf(os.Stderr, "  found %s\n", h)
		}
		return discover.Hub{}, errors.New("found hubs on this network, but there is no terminal to confirm one: pass --fingerprint <full SHA-256 from the dashboard> or --hub")
	}
	fmt.Println("Hubs on this network:")
	for i, h := range hubs {
		fmt.Printf("  %d) %s\n", i+1, h)
	}
	fmt.Println("Compare the whole fingerprint with the hub's dashboard (Add device) before you go on.")
	choice := 1
	r := bufio.NewReader(os.Stdin)
	if len(hubs) > 1 {
		fmt.Printf("Pair with which hub? [1-%d] ", len(hubs))
		line, _ := r.ReadString('\n')
		n, err := strconv.Atoi(strings.TrimSpace(line))
		if err != nil || n < 1 || n > len(hubs) {
			return discover.Hub{}, errors.New("no hub chosen")
		}
		choice = n
	}
	h := hubs[choice-1]
	fmt.Printf("Pair with the hub %q whose fingerprint is\n\n    %s\n\nIs every group the same as on the dashboard? [y/N] ", h.Name, discover.Fingerprint(h.CertSHA256))
	line, _ := r.ReadString('\n')
	if a := strings.ToLower(strings.TrimSpace(line)); a != "y" && a != "yes" {
		return discover.Hub{}, errors.New("pairing cancelled")
	}
	return h, nil
}

// confirmKeys asks on the terminal whether to trust keys the hub offered.
func confirmKeys(keys []trust.Key) bool {
	if st, err := os.Stdin.Stat(); err != nil || st.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	fmt.Println("The hub offers these publisher keys (they sign recipes and model packages):")
	for _, k := range keys {
		fmt.Printf("    keyId %s  (public key %s)\n", k.KeyID, k.PublicKey)
	}
	fmt.Print("Compare each keyId with the \"Trusted publisher keys\" on the Recipes page of the hub's dashboard (its admin can open it). Trust them? [y/N] ")
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	return strings.EqualFold(strings.TrimSpace(line), "y") || strings.EqualFold(strings.TrimSpace(line), "yes")
}

// ---- run ----

func cmdRun(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	always := fs.Bool("always", false, "ignore the guest policy (serve on battery and while the machine is in use); for dedicated machines and tests")
	idle := fs.Float64("idle-minutes", -1, "override policy.idleMinutes")
	debugLog := fs.Bool("debug", false, "debug logging")
	trial := fs.Duration("update-trial", 0, "internal: trial run of a downloaded update (exit 0 once healthy)")
	trialModel := fs.Bool("update-trial-model", false, "internal: the trial must load a model")
	trialRuntime := fs.Bool("update-trial-runtime", false, "internal: the trial must load the inference runtime")
	fs.Parse(args)
	lvl := slog.LevelInfo
	if *debugLog {
		lvl = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lvl}))
	p := paths()
	s, err := config.LoadSettings(p)
	if err != nil {
		return err
	}
	if *always {
		s.Policy.RequireAC, s.Policy.RequireIdle = false, false
	}
	if *idle >= 0 {
		s.Policy.IdleMinutes = *idle
	}
	creds, err := config.LoadCredentials(p)
	if err != nil {
		return err
	}
	if creds == nil {
		return errors.New("not paired: run `kinherd-node pair --hub https://<hub>` first")
	}
	if probs := guest.LowerPriority(); len(probs) > 0 {
		log.Warn("could not lower every priority", "problems", strings.Join(probs, "; "))
	}
	debug.SetMemoryLimit(int64(s.MemoryLimitMB) << 20)
	if s.TFLiteLibrary != "" {
		_, _ = runtime.Load(s.TFLiteLibrary)
	}
	if info, err := runtime.Info(); err != nil {
		log.Warn("no inference runtime: the node can pair and report its probe but serves no models", "err", err)
	} else {
		log.Info("runtime", "tflite", info.Version, "library", info.Library, "xnnpack", info.XNNPACK)
	}

	pr := collect(context.Background(), p, s, 0)
	cached := loadCachedBench(p, pr)
	if cached != nil {
		pr.Bench = cached
	}
	n, err := node.New(p, s, creds, log, Version)
	if err != nil {
		return err
	}
	exe, err := nodeBinary()
	if err != nil {
		return err
	}
	n.FindLlamaServer = findLlamaServer
	n.Probe, n.Facts = &pr, probe.DeviceFacts(pr, []string{"cpu"})
	n.Facts.DiskReadMBps = modelDiskMBps(s.LLM)
	var up *update.Updater
	if *trial == 0 {
		var why string
		if up, why = newUpdater(goruntime.GOOS, p, s, creds, log); up == nil {
			log.Info("self-update off", "reason", why)
		} else if rolled, err := up.Started(); err != nil {
			log.Error("update bookkeeping failed", "err", err)
		} else if rolled {
			log.Error("this version keeps failing to reach the hub: rolled back to the previous one")
			reexec(up.Exe, log)
		}
	}
	n.LoadInstalled()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	n.Hurry = stopSignals(stop)
	if cached == nil && s.BenchBudgetSec > 0 {
		go func() { // benchmark once the machine is idle (it is CPU-heavy); used from the next hello on
			for ctx.Err() == nil && !n.Serving() {
				time.Sleep(5 * time.Second)
			}
			if ctx.Err() != nil {
				return
			}
			full := collect(ctx, p, s, time.Duration(s.BenchBudgetSec*float64(time.Second)))
			if ctx.Err() == nil && full.Bench != nil {
				_ = config.WriteJSON(probeCachePath(p), full)
				n.SetProbe(&full)
				log.Info("benchmarks done; they go to the hub with the next hello")
			}
		}()
	}
	log.Info("starting", "version", Version, "hub", creds.WSURL, "policy", fmt.Sprintf("%+v", s.Policy))
	if *trial > 0 {
		go trialWatch(ctx, n, *trial, trialNeeds{model: *trialModel, runtime: *trialRuntime, keys: trialNeedsKeys()}, log)
		return n.Serve(ctx)
	}
	nodeCtx, stopNode := context.WithCancel(ctx)
	defer stopNode()
	readyc := make(chan readyUpdate, 1)
	if up != nil {
		go func() { // the installed version reached the hub: it stays
			for nodeCtx.Err() == nil {
				if n.Status().Link.State == hub.StateConnected {
					up.Healthy()
					return
				}
				time.Sleep(2 * time.Second)
			}
		}()
		trig := make(chan struct{}, 1)
		usr1 := make(chan os.Signal, 1)
		signal.Notify(usr1, syscall.SIGUSR1)
		go func() {
			for range usr1 {
				select {
				case trig <- struct{}{}:
				default:
				}
			}
		}()
		every := time.Duration(s.UpdateCheckHours * float64(time.Hour))
		go followReleases(nodeCtx, goruntime.GOOS, up, update.LoopOptions{First: time.Minute, Every: every, Jitter: 0, Auto: s.AutoUpdateOn(), Trigger: trig, Rand: randDur},
			func(st *update.Staged) {
				_, rterr := runtime.Info()
				readyc <- readyUpdate{staged: st, requireModel: modelsLoaded(n), requireRuntime: rterr == nil,
					requireKeys: keysRequired(n.SealingKeys())}
				log.Info("update ready: stopping the node for the trial run", "version", st.Manifest.Version)
				stopNode()
			})
	}
	n.WatchPairing = true
	err = n.Serve(nodeCtx)
	switch {
	case ctx.Err() != nil: // told to stop meanwhile
		if errors.Is(err, node.ErrRepaired) || errors.Is(err, node.ErrReset) {
			return nil
		}
	case errors.Is(err, node.ErrRepaired):
		reexec(exe, log)
	case errors.Is(err, node.ErrReset): // no error: the service manager restarts only after one
		return nil
	}
	select {
	case r := <-readyc:
		if ctx.Err() == nil {
			applyUpdate(ctx, up, r, args, log)
		}
	default:
	}
	return err
}

// stopSignals calls stop at the first SIGTERM or interrupt and returns a channel that closes when the node must not
// wait for its running jobs any longer: stopGrace after that, or at the second signal.
func stopSignals(stop func()) <-chan struct{} {
	sig := make(chan os.Signal, 2)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	hurry := make(chan struct{})
	go func() {
		<-sig
		stop()
		select {
		case <-sig:
		case <-time.After(stopGrace()):
		}
		close(hurry)
	}()
	return hurry
}

// stopGrace is how long running jobs may take after a SIGTERM: short enough that the node then still stops its
// llama-servers before the service manager kills it (launchd after 5 s, systemd after 90 s).
func stopGrace() time.Duration {
	if goruntime.GOOS == "darwin" {
		return 3 * time.Second
	}
	return 20 * time.Second
}

// loadCachedBench returns the cached benchmarks when they are from this hardware and under 7 days old.
func loadCachedBench(p config.Paths, cur probe.Probe) *probe.Bench {
	b, err := os.ReadFile(probeCachePath(p))
	if err != nil {
		return nil
	}
	var old probe.Probe
	if json.Unmarshal(b, &old) != nil || old.Bench == nil || old.ProbeVersion != probe.Version {
		return nil
	}
	t, err := time.Parse("2006-01-02T15:04Z", old.TakenAt)
	if err != nil || time.Since(t) > 7*24*time.Hour || old.CPU.Model != cur.CPU.Model || old.OS.Kernel != cur.OS.Kernel ||
		old.Compute.TFLite.Version != cur.Compute.TFLite.Version {
		return nil
	}
	return old.Bench
}

// ---- status ----

// servingState says whether the node serves, and if not what it waits for, in the words of the hub's pages.
func servingState(st node.Status) string {
	switch {
	case !st.Policy.Serving:
		return "PAUSED — " + st.Policy.Reason
	case st.Loading:
		return "STARTING — waiting until it has started (the chat model loads)"
	}
	return "SERVING"
}

// findLlamaServer is the llama-server installed on this machine ("" for none), also where a service's $PATH does not reach.
func findLlamaServer() string {
	home, _ := os.UserHomeDir()
	return setup.LiveEnv(home, "", goruntime.GOOS).FindLlamaServer()
}

func cmdStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	asJSON := fs.Bool("json", false, "print status.json")
	fs.Parse(args)
	p := paths()
	creds, cerr := config.LoadCredentials(p)
	st, running := readStatus(p)
	haveStatus := !st.UpdatedAt.IsZero()
	if *asJSON {
		return printJSON(os.Stdout, map[string]any{"running": running, "paired": creds != nil, "status": st})
	}
	svc := serviceState()
	set, serr := config.LoadSettings(p)
	var keys []trust.Key
	fmt.Printf("kinherd-node %s\n", Version)
	if serr != nil {
		fmt.Printf("Config:   error: %v (%s; the node does not start until this is fixed)\n", serr, filepath.Join(p.Config, "config.json"))
	}
	switch {
	case cerr != nil:
		fmt.Printf("Pairing:  error: %v\n", cerr)
	case creds == nil:
		fmt.Println("Pairing:  not paired (kinherd-node pair --hub https://<hub>)")
	default:
		pend := ""
		if creds.Pending {
			pend = " · waiting for approval on the hub"
		}
		fmt.Printf("Pairing:  %s as %q via %s%s\n", creds.HubName, creds.NodeName, creds.WSURL, pend)
		ts := node.LoadTrust(p, creds, slog.New(slog.NewTextHandler(io.Discard, nil)))
		keys = ts.Keys
		auto := ""
		if serr == nil {
			auto = fmt.Sprintf(", automatic recipes %v", node.AutoApplyRecipes(set, creds, len(ts.Keys)))
		}
		fmt.Printf("Trust:    %d publisher key(s) (trust update serial %d)%s\n", len(ts.Keys), ts.Serial, auto)
	}
	for _, q := range pkg.ListQuarantine(p.Models()) { // docs/MODEL_PACKAGE.md, *When a publisher key is removed*
		why := "signed by removed publisher key " + q.KeyID
		if strings.HasPrefix(q.Reason, "revoked by") { // a signed revocation list (docs/REVOCATION.md)
			why = q.Reason
		}
		fmt.Printf("Quarantine: %s v%s, %s, since %s (%s)\n", q.ID, q.Version, why, q.At.Format(time.RFC3339), q.Dir)
	}
	fmt.Printf("Service:  %s (%s %s)\n", svc, serviceKind(), unitPath())
	if fp := jobkey.ReadFingerprint(p.Config); fp != "" { // what people compare before pinning (docs/E2E.md §5)
		state := ""
		if st.Link.Sealing != "" {
			state = " · " + st.Link.Sealing
		}
		fmt.Printf("Sealing:  device key %s%s (compare with the hub's Nodes page before trusting this node)\n", sealing.Short(fp), state)
	}
	if serr == nil {
		off := ""
		if creds != nil {
			_, off = newUpdater(goruntime.GOOS, p, set, creds, slog.New(slog.DiscardHandler))
		}
		printUpdateStatus(os.Stdout, goruntime.GOOS, p, set, creds, off)
		inForce := 0
		if running {
			inForce = st.Link.Limit
		}
		if w := slotsWarning(set, inForce); w != "" {
			fmt.Println(w)
		}
	}
	if !running {
		if haveStatus {
			fmt.Printf("Node:     not running (last update %s)\n", st.UpdatedAt.Format(time.RFC3339))
		} else {
			fmt.Println("Node:     not running")
		}
		return nil
	}
	prio := ""
	if st.Priority != "" && st.Priority != "unknown" { // a Mac does not say
		prio = ", " + st.Priority
	}
	fmt.Printf("Node:     pid %d, up %s%s\n", st.PID, time.Since(st.StartedAt).Round(time.Second), prio)
	fmt.Printf("Policy:   %s (since %s)\n", servingState(st), st.Policy.Since.Format("15:04:05"))
	if !st.Policy.Serving && !st.Policy.ResumeAt.IsZero() {
		fmt.Printf("          earliest resume %s if nothing changes\n", st.Policy.ResumeAt.Format("15:04:05"))
	}
	if st.Policy.CPUHidden {
		fmt.Println("          CPU load is not visible on this system: other programs' work does not pause the node")
	}
	l := st.Link
	line := string(l.State)
	if line == "" {
		line = "starting"
	}
	if l.State == hub.StateConnected {
		line = "connected to " + l.HubName + " as " + l.NodeName
		if l.Via != "" {
			line += " (" + l.Via + ", " + l.URL + ")"
		}
		if l.Pending {
			line += " · waiting for approval"
		}
	} else if l.State == hub.StateBackoff {
		line = fmt.Sprintf("reconnecting at %s", l.RetryAt.Format("15:04:05"))
	}
	fmt.Printf("Hub link: %s\n", line)
	fmt.Printf("Jobs:     served %d, failed %d, refused busy %d, running %d\n", l.Served, l.Failed, l.Busy, l.InFlight)
	if l.LastError != "" {
		fmt.Printf("          last error: %s\n", l.LastError)
	}
	fmt.Printf("Runtime:  %s\n", st.Runtime)
	fmt.Printf("Models:   %d MB of the memory budget in use\n", st.MemoryMB)
	var chats []llm.Status // the packages' first, as in st.LLM
	for _, m := range st.Models {
		if c := (llm.Status{ID: m.ID, State: m.State, Error: m.Error}); m.Error != "" && chatPackage(p, keys, c) != nil { // without a llama-server
			chats = append(chats, c)
			continue
		}
		extra := ""
		if m.Error != "" {
			extra = " — " + m.Error
		}
		fmt.Printf("  %-28s v%-8s %-8s %-12s runs %-5d p50 %.1f ms%s\n", m.ID, m.Version, m.State, m.Backend, m.Runs, m.P50Ms, extra)
	}
	for d, why := range st.Rejected {
		fmt.Printf("  rejected %s: %s\n", d, why)
	}
	for _, l := range sandboxWarnings(st.LLM) { // never a silent fallback: on top, not under the model
		fmt.Println(l)
	}
	chats = append(chats, st.LLM...)
	if len(chats) > 0 {
		fmt.Println("Chat:     llama-server models (docs/LLM.md)")
	}
	for i, m := range chats {
		extra := ""
		if m.PID > 0 {
			extra = fmt.Sprintf(" pid %d %s", m.PID, m.URL)
		}
		if m.Restarts > 0 {
			extra += fmt.Sprintf(", %d restart(s)", m.Restarts)
		}
		switch m.Pin {
		case llm.PinConfig:
			extra += ", pinned (config.json)"
		case llm.PinFirstUse:
			extra += ", pinned on first use"
		case llm.PinNone:
			extra += ", unpinned"
		}
		if m.Error != "" {
			extra += " — " + m.Error
		}
		if m.Waiting != "" {
			extra += " — " + m.Waiting
		}
		fmt.Printf("  %-28s %-8s %-16s%s\n", m.ID, m.State, m.Backend, extra)
		if !slices.ContainsFunc(chats[:i], func(c llm.Status) bool { return c.ID == m.ID }) { // else config.json's, which the package hides
			if q := chatPackage(p, keys, m); q != nil {
				printPackage(os.Stdout, q, keys, m, st)
			}
		}
		if l := launchLine(m); l != "" {
			fmt.Printf("    launch: %s\n", l)
		}
		printSandbox(os.Stdout, m.Sandbox)
		for _, w := range m.Warnings {
			fmt.Printf("    warning: %s\n", w)
		}
	}
	if st.Recipe != "" {
		fmt.Printf("Recipe:   %s\n", st.Recipe)
	}
	if r := st.Revocations; r != nil && r.OtherOwners != "" { // docs/REVOCATION.md
		line := fmt.Sprintf("serial %d, until %s, confirmed %s", r.Serial, r.NotAfter.Format(time.RFC3339), r.CheckedAt.Format(time.RFC3339))
		if r.Serial == 0 {
			line = "none yet (the hub publishes lists)"
		}
		fmt.Printf("Revoked:  list %s\n", line)
		if r.OtherOwners == "refused" {
			fmt.Printf("          WARNING: jobs of other owners are refused: %s (own jobs still run)\n", r.Reason)
		}
	}
	return nil
}

// slotsWarning says when the chat models have more slots than the node runs jobs at once, "" when they do not. The hub
// has the same limit on its side (nodes.maxInFlight); the lower one counts: inForce, when the node runs (0: unknown).
func slotsWarning(s config.Settings, inForce int) string {
	slots := 0
	for _, c := range s.LLM {
		slots += max(c.Parallel, 1)
	}
	limit := s.MaxInFlight
	if limit <= 0 {
		limit = config.Defaults().MaxInFlight
	}
	if inForce > 0 {
		limit = inForce
	}
	if slots <= limit {
		return ""
	}
	return fmt.Sprintf("WARNING:  the chat models have %d slots together (llm[].parallel), but this node runs at most %d jobs at once: raise maxInFlight in "+
		"config.json and nodes.maxInFlight on the hub (default 2 each, the lower one counts), or lower parallel", slots, limit)
}

// modelDiskMBps is the read speed of the slowest volume that holds a chat model file the node starts
// (probe.DiskReadMBps: a few seconds per volume at most, no writes), 0 when there is none or it is unknown.
func modelDiskMBps(list []llm.Config) int {
	slowest := 0
	for _, c := range list {
		if c.URL != "" || c.Model == "" {
			continue
		}
		if v := probe.DiskReadMBps(c.Model); v > 0 && (slowest == 0 || v < slowest) {
			slowest = v
		}
	}
	return slowest
}

// launchLine is the speculative decoding type, env pairs and runtime of a chat model's launch, "" for a plain
// launch (no spec type, env or runtime).
func launchLine(m llm.Status) string {
	var parts []string
	if m.SpecType != "" && m.SpecType != "none" {
		parts = append(parts, "speculative decoding "+m.SpecType)
	}
	if len(m.Env) > 0 {
		parts = append(parts, "env "+strings.Join(m.Env, " "))
	}
	if m.Runtime != "" {
		parts = append(parts, "runtime "+m.Runtime)
	}
	return strings.Join(parts, ", ")
}

// sandboxWarnings are the top-level status lines for chat models whose llama-server serves only its owner here:
// no sandbox, a shared network namespace, a sandbox with gaps or not checked (other owners' jobs are refused).
func sandboxWarnings(ms []llm.Status) []string {
	var out []string
	for _, m := range ms {
		if m.OwnerOnly == "" || m.Sandbox == nil {
			continue
		}
		head := "is not fully sandboxed"
		if m.Sandbox.Kind == llm.KindNone {
			head = "runs WITHOUT A SANDBOX"
		}
		out = append(out, fmt.Sprintf("WARNING:  chat model %s %s (%s): only you may use it, other owners' jobs are refused "+
			"(docs/LLM.md, \"Sandbox\")", m.ID, head, m.OwnerOnly))
	}
	return out
}

// printSandbox prints how a chat model's llama-server is contained (docs/LLM.md, "Sandbox").
func printSandbox(w io.Writer, sb *llm.SandboxStatus) {
	if sb == nil {
		return
	}
	how := sb.Kind
	if sb.Socket {
		how += ", unix socket"
	}
	if sb.Kind == llm.KindNone && sb.Mode != llm.SandboxOff {
		how = "NONE (" + how + ")"
	}
	checked := ""
	if sb.Checked {
		checked = ", checked on the running process"
	}
	fmt.Fprintf(w, "    sandbox: %s (mode %s%s)\n", how, sb.Mode, checked)
	if len(sb.Active) > 0 {
		fmt.Fprintf(w, "      active: %s\n", strings.Join(sb.Active, "; "))
	}
	for _, m := range sb.Missing {
		fmt.Fprintf(w, "      not applied: %s\n", m)
	}
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	return syscall.Kill(pid, 0) == nil
}

// ---- service: service.go ----

func cmdUninstall(args []string) error {
	fs := flag.NewFlagSet("uninstall", flag.ExitOnError)
	yes := fs.Bool("yes", false, "do not ask")
	keepBinary := fs.Bool("keep-binary", false, "leave the kinherd-node binary in place")
	fs.Parse(args)
	p := paths()
	exe, _ := os.Executable()
	exe, _ = filepath.EvalSymlinks(exe)
	home, _ := os.UserHomeDir()
	removeBin := !*keepBinary && exe != "" && strings.HasPrefix(exe, filepath.Join(home, ".local", "bin")+string(os.PathSeparator))
	fmt.Println("This stops the node and deletes:")
	fmt.Printf("  %s\n  %s (token, settings)\n  %s (models, cache)\n  %s (status)\n", unitPath(), p.Config, p.Data, p.State)
	if removeBin {
		fmt.Printf("  %s (and %s.prev, kept by updates)\n  %s (TFLite library)\n", exe, exe, filepath.Join(home, ".local", "lib", config.App))
	}
	if !*yes {
		fmt.Print("Continue? [y/N] ")
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		if a := strings.ToLower(strings.TrimSpace(line)); a != "y" && a != "yes" {
			return errors.New("cancelled")
		}
	}
	creds, _ := config.LoadCredentials(p)
	removeService()
	// a node started by hand (`kinherd-node run`)
	var st node.Status
	if b, err := os.ReadFile(filepath.Join(p.State, "status.json")); err == nil && json.Unmarshal(b, &st) == nil && st.PID != os.Getpid() && processAlive(st.PID) {
		if nodeRun.MatchString(commandLine(st.PID)) {
			for i := 0; i < 100 && processAlive(st.PID); i++ {
				if i%50 == 0 { // the second one ends its wait for running jobs (stopSignals)
					_ = syscall.Kill(st.PID, syscall.SIGTERM)
				}
				time.Sleep(100 * time.Millisecond)
			}
		}
	}
	for _, d := range []string{p.Config, p.Data, p.State} {
		if err := os.RemoveAll(d); err != nil {
			fmt.Fprintln(os.Stderr, "cannot remove", d+":", err)
		}
	}
	if removeBin {
		removeBinary(exe, home)
	}
	fmt.Println("Removed.")
	if creds != nil {
		fmt.Printf("The hub still lists node %q: reject or revoke it on %s (Nodes / Keys); its token is gone from this machine.\n", creds.NodeName, creds.Hub)
	}
	return nil
}

// nodeRun matches the command line of a node (`kinherd-node run`), not of another program that names one of its files.
var nodeRun = regexp.MustCompile(`^(\S.*/)?(kinherd-node|aigw-node)[^/ ]* run( |$)`)

// commandLine is the command line of process pid, "" when there is none.
func commandLine(pid int) string {
	if goruntime.GOOS == "linux" {
		b, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		return strings.TrimSpace(strings.ReplaceAll(string(b), "\x00", " "))
	}
	b, _ := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "command=").Output()
	return strings.TrimSpace(string(b))
}

// removeBinary deletes the installed binary and what the installer and the updater keep next to it: <exe>.prev and
// <exe>.new (updater), the aigw-node link (old name) and the TFLite library dir ~/.local/lib/aigw-node.
func removeBinary(exe, home string) {
	for _, f := range []string{exe, exe + ".prev", exe + ".new"} {
		_ = os.Remove(f)
	}
	// the old name aigw-node: a link to this binary that the installer keeps for the transition
	if alias := filepath.Join(filepath.Dir(exe), "aigw-node"); alias != exe {
		if t, err := filepath.EvalSymlinks(alias); err != nil || t == exe {
			_ = os.Remove(alias)
		}
	}
	if home != "" && filepath.IsAbs(home) && config.App != "" {
		_ = os.RemoveAll(filepath.Join(home, ".local", "lib", config.App))
	}
}

func cmdReset(args []string) error {
	fs := flag.NewFlagSet("reset", flag.ExitOnError)
	fs.Parse(args)
	p := paths()
	ctx, stop := untilStopped() // from here on: once the key is gone from the disk, only this command can still ask the hub
	defer stop()
	old, lerr := config.LoadCredentials(p)
	if err := config.RemoveCredentials(p); err != nil {
		return err
	}
	fmt.Println("Pairing forgotten (token and hub pin removed). Installed models are kept. Pair again with `kinherd-node pair`.")
	if st, ok := runningNode(p); ok {
		fmt.Println(restartNote(st, "stops"))
	}
	switch {
	case lerr != nil:
		fmt.Printf("The old key could not be read (%v): remove this node on the hub yourself (the dashboard's Nodes page, or Devices in your account).\n", lerr)
	case old != nil:
		fmt.Println(removeOldKey(ctx, p, old))
	}
	return nil
}
