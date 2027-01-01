// SPDX-License-Identifier: Apache-2.0

// Command kinherd (old name: aigw) is the Kinherd hub operator CLI, and the proxy that seals an app's requests: publisher keys, signing and verifying recipes and model package
// manifests, pushing packages and recipes to a hub, pairing codes, and adding an Android device over adb.
// See docs/RECIPES.md and docs/PAIRING.md.
//
//	kinherd keygen   [-out DIR] [-name NAME]                     Ed25519 publisher key → NAME.key (secret) + NAME.pub
//	kinherd sign     -key NAME.key FILE…                         sign recipe.yaml / manifest.json in place (-o for one file)
//	kinherd verify   [-pub NAME.pub]… [-dev] FILE…               check signatures (and a manifest's model sha256)
//	kinherd package  push [-replace] DIR                         upload a package directory to the hub
//	kinherd recipe   push [-replace] FILE…                       upload signed recipes to the hub
//	kinherd trust    new|sign|verify|push|list                   publisher key rotation (signed trust updates)
//	kinherd revoke   new|sign|verify|push|list                   signed revocation lists (docs/REVOCATION.md)
//	kinherd pair     [-name NAME] [-ttl 15]                      create a pairing code, print it with a terminal QR
//	kinherd device   add -adb SERIAL -apk PATH|URL [-name NAME]  fingerprint, install the right flavor, pair, wait online
//	kinherd export   -owner ID [-no-history] > FILE              an account's aigw-export-v1 file (docs/ACCOUNTS.md)
//	kinherd import   [-keep-limits] FILE                         create the account from a file on this hub
//	kinherd proxy    -pin NAME=FINGERPRINT…                       an OpenAI API on this computer that seals for a hub (docs/PROXY.md)
//	kinherd version                                              the version and commit of this binary
//
// Hub commands use -hub (env AIGW_HUB, default http://localhost:8080) and the admin key from -admin-key-file or
// env AIGW_ADMIN_KEY / AIGW_ADMIN_KEY_FILE; proxy uses a client key.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"slices"
	"strings"
	"unicode"

	"kinherd.dev/hub/server/internal/envcompat"
)

// Set with -ldflags "-X main.version=…".
var version = "dev"

func main() {
	envcompat.Apply()                       // KINHERD_* over AIGW_*; the AIGW_* names keep working
	envcompat.Deprecated("aigw", "kinherd") // aigw: the name before the rename, kept as a link
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(2)
		}
		printError(os.Stderr, err)
		os.Exit(1)
	}
}

// printError prints err without control characters: it can hold the text of a hub, which a terminal would obey.
func printError(w io.Writer, err error) {
	fmt.Fprintln(w, "kinherd:", strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, err.Error()))
}

const usage = `usage: kinherd <command> [flags]

  keygen   [-out DIR] [-name NAME]               new Ed25519 publisher key (NAME.key is secret, NAME.pub is public)
  sign     -key NAME.key [-o OUT] FILE…          sign recipe YAML/JSON, manifest.json or release.json (in place unless -o)
  verify   [-pub NAME.pub]… [-dev] FILE…         verify signatures; manifests also check the model file's sha256
  package  push [-replace] DIR                   upload a package directory (manifest.json + files) to the hub
  recipe   push [-replace] FILE…                 upload signed recipes to the hub
  recipe   match -adb SERIAL                     show the hub's recipes for a device (best first)
  trust    new -prev N [-add K.pub[=NAME]]… [-remove KEYID]… [-days 180] [-threshold N] [-o FILE]
  trust    sign -key K.key FILE…                 add a signature by a key the nodes trust now (repeat for a threshold)
  trust    verify -pub K.pub… [-dev] [-serial N] FILE…   apply the updates in order as a node would
  trust    push FILE… / trust list               upload a signed trust update to the hub / show the hub's chain
  revoke   new -serial N [-package ID@VER[#SHA]]… [-recipe ID@VER]… [-from OLD.json] [-days 7] [-key K.key] [-o FILE]
  revoke   sign -key K.key FILE / revoke verify -pub K.pub… [-dev] FILE…   sign / check a revocation list
  revoke   push FILE / revoke list                upload a signed revocation list to the hub / show the hub's lists
  release  manifest -release TAG [-version V] [-channel stable] [-version-code N] [-notes-file F] DIR
                                                 write DIR/release.json (the unsigned update manifest) from DIR's files
  release  sign-sums -key K.key [-append] DIR   sign DIR/SHA256SUMS (→ SHA256SUMS.sig, listed in release.json; sign that after)
  release  verify-sums [-pub K.pub]… [-dev] [-release TAG] DIR   check SHA256SUMS.sig and the files against SHA256SUMS
  release  push [-replace] [-latest] DIR         upload a signed release (release.json + files) to the hub
  release  list                                  the hub's releases and channels
  pair     [-name NAME] [-ttl MIN]               create a one-time pairing code and print its QR
  device   add -adb SERIAL -apk PATH|URL [...]   pair an Android device end to end (see docs/PAIRING.md)
  export   -owner ID [-no-history] > FILE        an account's aigw-export-v1 file (keys without secrets, devices, groups, …)
  import   [-keep-limits] FILE                   create the account from a file: new key secrets and a passkey enrolment link
  proxy    -pin NAME=FINGERPRINT… [-hub URL] [-key-file FILE] [-port N]
                                                 an OpenAI API on this computer that seals each request for a hub (docs/PROXY.md)
  version                                        this binary's version and commit

kinherd help <command>, or -h after a command, lists its flags.

hub flags (package, recipe, release push/list, trust push/list, revoke push/list, pair, device, export, import): -hub URL (env AIGW_HUB), -admin-key-file FILE (env AIGW_ADMIN_KEY[_FILE])
`

func run(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return flag.ErrHelp
	}
	help := slices.ContainsFunc(args[1:], isHelp)
	if args[0] == "help" && len(args) > 1 {
		args, help = args[1:], true
	}
	if args[0] == "help" || isHelp(args[0]) {
		fmt.Fprint(stdout, usage)
		return nil
	}
	if !help {
		return command(args[0], args[1:], stdout, stderr)
	}
	// Only the command's own words stay: behind a file name -h would be one more file, and the command would run.
	n := 1
	if slices.Contains(groups, args[0]) {
		n = min(2, len(args))
	}
	if err := command(args[0], append(slices.Clone(args[1:n]), "-h"), stdout, stdout); !errors.Is(err, flag.ErrHelp) {
		return err
	}
	return nil
}

// groups are the commands with subcommands.
var groups = []string{"package", "recipe", "trust", "revoke", "release", "device"}

func isHelp(arg string) bool { return arg == "-h" || arg == "-help" || arg == "--help" }

// commandUsage is the part of usage about a command ("sign", "trust new"), or about its whole group ("trust").
func commandUsage(name string) string {
	cmd, sub, _ := strings.Cut(name, " ")
	var group, own strings.Builder
	in, inOwn := false, false
	for line := range strings.Lines(usage) {
		if f := strings.Fields(line); !strings.HasPrefix(line, "     ") { // else: the line before goes on
			in = len(f) > 0 && strings.HasPrefix(line, "  ") && f[0] == cmd
			inOwn = in && sub != "" && (f[1] == sub || strings.Contains(line, "/ "+name+" "))
		}
		if in {
			group.WriteString(line)
		}
		if inOwn {
			own.WriteString(line)
		}
	}
	if own.Len() > 0 {
		return own.String()
	}
	return group.String()
}

func command(cmd string, rest []string, stdout, stderr io.Writer) error {
	sub := func() (string, []string, error) {
		if len(rest) == 0 {
			return "", nil, fmt.Errorf("%s: missing subcommand\n%s", cmd, usage)
		}
		if isHelp(rest[0]) {
			fmt.Fprint(stdout, "usage: kinherd <command> [flags]\n\n", commandUsage(cmd))
			return "", nil, flag.ErrHelp
		}
		return rest[0], rest[1:], nil
	}
	switch cmd {
	case "version", "-version", "--version":
		fmt.Fprintln(stdout, version, buildCommit())
		return nil
	case "keygen":
		return keygen(rest, stdout, stderr)
	case "sign":
		return sign(rest, stdout, stderr)
	case "verify":
		return verify(rest, stdout, stderr)
	case "package":
		s, r, err := sub()
		if err != nil {
			return err
		}
		if s != "push" {
			return fmt.Errorf("package %s: unknown (push)", s)
		}
		return packagePush(r, stdout, stderr)
	case "recipe":
		s, r, err := sub()
		if err != nil {
			return err
		}
		switch s {
		case "push":
			return recipePush(r, stdout, stderr)
		case "match":
			return recipeMatch(r, stdout, stderr)
		}
		return fmt.Errorf("recipe %s: unknown (push, match)", s)
	case "trust":
		s, r, err := sub()
		if err != nil {
			return err
		}
		return trustCmd(s, r, stdout, stderr)
	case "revoke":
		s, r, err := sub()
		if err != nil {
			return err
		}
		return revokeCmd(s, r, stdout, stderr)
	case "release":
		s, r, err := sub()
		if err != nil {
			return err
		}
		return releaseCmd(s, r, stdout, stderr)
	case "pair":
		return pair(rest, stdout, stderr)
	case "export":
		return exportCmd(rest, stdout, stderr)
	case "import":
		return importCmd(rest, stdout, stderr)
	case "proxy":
		return proxyCmd(rest, stdout, stderr)
	case "device":
		s, r, err := sub()
		if err != nil {
			return err
		}
		if s != "add" {
			return fmt.Errorf("device %s: unknown (add)", s)
		}
		return deviceAdd(r, stdout, stderr)
	}
	return fmt.Errorf("unknown command %q\n%s", cmd, usage)
}

// buildCommit is the commit Go recorded when it built this binary from a checkout.
func buildCommit() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			if s.Key == "vcs.revision" {
				return s.Value
			}
		}
	}
	return "unknown"
}

// flags makes a FlagSet that reports errors instead of exiting.
func flags(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet("kinherd "+name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(stderr, "usage: kinherd <command> [flags]\n\n", commandUsage(name), "\nflags:\n")
		fs.PrintDefaults()
	}
	return fs
}

// multi is a repeatable string flag.
type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }
