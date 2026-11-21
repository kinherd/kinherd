// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/node"
	"kinherd.dev/hub/node-linux/internal/trust"
)

// cmdVerifySums checks a release's SHA256SUMS.sig. install.sh uses it when the machine has no openssl that can
// verify Ed25519 but has a kinherd-node installed earlier (a reinstall or upgrade): that binary was itself verified
// when it was installed, so it is a sound verifier. The new, just-downloaded binary is never used for this
// (docs/UPDATES.md, trust chain).
func cmdVerifySums(args []string) error {
	fs := flag.NewFlagSet("verify-sums", flag.ExitOnError)
	release := fs.String("release", "", "the release SHA256SUMS must belong to (required)")
	var pubs multi
	fs.Var(&pubs, "pub", "also trust this publisher key: KEYID=BASE64 or BASE64 (repeatable)")
	own := fs.Bool("own-keys", true, "also trust this node's publisher keys (from pairing and applied trust updates)")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "usage: kinherd-node verify-sums --release TAG [--pub KEYID=BASE64]… SHA256SUMS SHA256SUMS.sig")
		fs.PrintDefaults()
	}
	fs.Parse(args)
	if *release == "" || fs.NArg() != 2 {
		fs.Usage()
		os.Exit(2)
	}
	kids, err := verifySums(paths(), *own, *release, pubs, fs.Arg(0), fs.Arg(1))
	if err != nil {
		return err
	}
	fmt.Printf("SHA256SUMS of %s: signature ok (keyId %s)\n", *release, strings.Join(kids, ", "))
	return nil
}

func verifySums(p config.Paths, own bool, release string, pubs []string, sumsPath, sigPath string) ([]string, error) {
	var keys []trust.Key
	for _, s := range pubs {
		kid, pub, ok := strings.Cut(s, "=")
		if !ok || len(kid) != 16 {
			kid, pub = "", s // a bare base64 key (which may end in "=")
		}
		keys = append(keys, trust.Key{KeyID: kid, PublicKey: pub})
	}
	if own {
		creds, err := config.LoadCredentials(p)
		if err != nil {
			return nil, err
		}
		if creds != nil {
			keys = append(keys, node.LoadTrust(p, creds, slog.New(slog.NewTextHandler(io.Discard, nil))).Keys...)
		}
	}
	kr, err := trust.NewKeyring(keys)
	if err != nil {
		return nil, err
	}
	if kr.Len() == 0 {
		if !own {
			return nil, errors.New("no publisher keys to verify with (no --pub, and --own-keys=false)")
		}
		return nil, errors.New("no publisher keys to verify with (not paired, and no --pub)")
	}
	sums, err := os.ReadFile(sumsPath)
	if err != nil {
		return nil, err
	}
	sig, err := os.ReadFile(sigPath)
	if err != nil {
		return nil, err
	}
	return kr.VerifySums(release, sums, sig)
}
