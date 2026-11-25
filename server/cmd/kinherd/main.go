// SPDX-License-Identifier: Apache-2.0

// Command kinherd (old name: aigw) is the Kinherd hub operator CLI: publisher keys, signing and verifying recipes and model package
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
//	kinherd import   FILE                                        create the account from a file on this hub
//
// Hub commands use -hub (env AIGW_HUB, default http://localhost:8080) and the admin key from -admin-key-file or
// env AIGW_ADMIN_KEY / AIGW_ADMIN_KEY_FILE.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"kinherd.dev/hub/server/internal/envcompat"
)

func main() {
	envcompat.Apply()                       // KINHERD_* over AIGW_*; the AIGW_* names keep working
	envcompat.Deprecated("aigw", "kinherd") // aigw: the name before the rename, kept as a link
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(2)
		}
		fmt.Fprintln(os.Stderr, "kinherd:", err)
		os.Exit(1)
	}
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
  import   FILE                                  create the account from a file: new key secrets and a passkey enrolment link

hub flags (package, recipe, release push/list, trust push/list, revoke push/list, pair, device, export, import): -hub URL (env AIGW_HUB), -admin-key-file FILE (env AIGW_ADMIN_KEY[_FILE])
`

func run(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprint(stderr, usage)
		if len(args) == 0 {
			return flag.ErrHelp
		}
		return nil
	}
	cmd, rest := args[0], args[1:]
	sub := func() (string, []string, error) {
		if len(rest) == 0 {
			return "", nil, fmt.Errorf("%s: missing subcommand\n%s", cmd, usage)
		}
		return rest[0], rest[1:], nil
	}
	switch cmd {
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

// flags makes a FlagSet that reports errors instead of exiting.
func flags(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet("kinherd "+name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs
}

// multi is a repeatable string flag.
type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }
