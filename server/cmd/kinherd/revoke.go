// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/revocation"
	"kinherd.dev/hub/server/internal/signing"
	"kinherd.dev/hub/server/internal/trustupdate"
	"kinherd.dev/hub/server/seed"
)

// revokeCmd: kinherd revoke new | sign | verify | push | list (docs/REVOCATION.md).
func revokeCmd(s string, args []string, stdout, stderr io.Writer) error {
	switch s {
	case "new":
		return revokeNew(args, stdout, stderr)
	case "sign":
		return revokeSign(args, stdout, stderr)
	case "verify":
		return revokeVerify(args, stdout, stderr)
	case "push":
		return revokePush(args, stdout, stderr)
	case "list":
		return revokeList(args, stdout, stderr)
	}
	return fmt.Errorf("revoke %s: unknown (new, sign, verify, push, list)", s)
}

func revokeNew(args []string, stdout, stderr io.Writer) error {
	fs := flags("revoke new", stderr)
	serial := fs.Int64("serial", 0, "this list's serial: above the hub's current one (see kinherd revoke list)")
	var pkgs, recipes multi
	fs.Var(&pkgs, "package", "package to revoke: ID@VERSION, ID@* or ID@VERSION#MANIFEST_SHA256 (repeatable)")
	fs.Var(&recipes, "recipe", "recipe to revoke: ID@VERSION or ID@* (repeatable)")
	from := fs.String("from", "", "start from the entries of this list file (the full list must be repeated in every new one)")
	days := fs.Int("days", revocation.DefaultDays, "valid for this many days (at most 31): sign a new list before then")
	note := fs.String("note", "", "free text shown in logs")
	keyPath := fs.String("key", "", "sign it at once with this publisher key (else run kinherd revoke sign)")
	out := fs.String("o", "", "output file (default stdout)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *serial < 1 {
		return errors.New("revoke new: -serial N is required (above the hub's current serial)")
	}
	var ps []revocation.Package
	var rs []revocation.Recipe
	if *from != "" {
		b, err := os.ReadFile(*from)
		if err != nil {
			return err
		}
		l, err := revocation.Parse(b)
		if err != nil {
			return fmt.Errorf("revoke new: -from %s: %w", *from, err)
		}
		ps, rs = l.Packages, l.Recipes
	}
	for _, a := range pkgs {
		p, err := revocation.ParsePackageArg(a)
		if err != nil {
			return fmt.Errorf("revoke new: -package %w", err)
		}
		ps = append(ps, p)
	}
	for _, a := range recipes {
		r, err := revocation.ParseRecipeArg(a)
		if err != nil {
			return fmt.Errorf("revoke new: -recipe %w", err)
		}
		rs = append(rs, r)
	}
	now := time.Now().UTC().Truncate(time.Second)
	doc := revocation.New(*serial, now, now.Add(time.Duration(*days)*24*time.Hour), ps, rs, *note)
	if _, err := revocation.FromDoc(doc); err != nil {
		return fmt.Errorf("revoke new: %w", err)
	}
	signed := ""
	if *keyPath != "" {
		priv, err := signing.ReadPrivateFile(*keyPath)
		if err != nil {
			return fmt.Errorf("revoke new: %s: %w", *keyPath, err)
		}
		sig, err := revocation.Sign(doc, priv)
		if err != nil {
			return fmt.Errorf("revoke new: %w", err)
		}
		signed = "signed by " + sig.KeyID
	}
	b, _ := json.MarshalIndent(doc, "", "  ")
	b = append(b, '\n')
	if *out == "" {
		_, err := stdout.Write(b)
		return err
	}
	if err := os.WriteFile(*out, b, 0o644); err != nil {
		return err
	}
	if signed == "" {
		signed = "unsigned: run kinherd revoke sign -key <a trusted publisher key>"
	}
	fmt.Fprintf(stdout, "wrote     %s (serial %d, %d package(s), %d recipe(s), until %s, %s)\n", *out, *serial, len(ps), len(rs),
		doc["notAfter"], signed)
	return nil
}

func revokeSign(args []string, stdout, stderr io.Writer) error {
	fs := flags("revoke sign", stderr)
	keyPath := fs.String("key", os.Getenv("AIGW_PUBLISHER_KEY_FILE"), "private key of a publisher key the hub and nodes trust (env AIGW_PUBLISHER_KEY_FILE)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *keyPath == "" || fs.NArg() == 0 {
		return errors.New("revoke sign: need -key and at least one file")
	}
	priv, err := signing.ReadPrivateFile(*keyPath)
	if err != nil {
		return fmt.Errorf("revoke sign: %s: %w", *keyPath, err)
	}
	for _, f := range fs.Args() {
		b, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		doc, err := trustupdate.ParseObject(b)
		if err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
		sig, err := revocation.Sign(doc, priv)
		if err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
		out, _ := json.MarshalIndent(doc, "", "  ")
		if err := os.WriteFile(f, append(out, '\n'), 0o644); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "signed    %s (serial %d, keyId %s)\n", f, doc["serial"], sig.KeyID)
	}
	return nil
}

func revokeVerify(args []string, stdout, stderr io.Writer) error {
	fs := flags("revoke verify", stderr)
	var pubs multi
	fs.Var(&pubs, "pub", "a key the node trusts: FILE.pub or base64 (repeatable)")
	dev := fs.Bool("dev", false, "trust the repository's DEV seed key")
	at := fs.String("at", "", "check at this time instead of now (2026-11-26T00:00:00Z)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	keys := signing.NewKeyring()
	if *dev {
		pubs = append(pubs, seed.DevPublisherKey)
	}
	for _, p := range pubs {
		k, err := readPub(p)
		if err != nil {
			return fmt.Errorf("revoke verify: -pub %w", err)
		}
		keys.Add(k)
	}
	if keys.Len() == 0 || fs.NArg() == 0 {
		return errors.New("revoke verify: need -pub (or -dev) and at least one file")
	}
	now := time.Now()
	if *at != "" {
		t, err := time.Parse(revocation.TimeLayout, *at)
		if err != nil {
			return errors.New("revoke verify: -at: want e.g. 2026-11-26T00:00:00Z")
		}
		now = t
	}
	for _, f := range fs.Args() {
		b, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		l, err := revocation.Parse(b)
		var kid string
		if err == nil {
			kid, err = l.Check(keys, now)
		}
		if err != nil {
			fmt.Fprintf(stdout, "FAIL      %s: %v\n", f, err)
			return fmt.Errorf("%s: %w", f, err)
		}
		fmt.Fprintf(stdout, "ok        %s (serial %d, signed by %s, %d package(s), %d recipe(s), until %s)\n", f, l.Serial, kid,
			len(l.Packages), len(l.Recipes), l.NotAfter.Format(revocation.TimeLayout))
	}
	return nil
}

func revokePush(args []string, stdout, stderr io.Writer) error {
	fs := flags("revoke push", stderr)
	client := hubFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("revoke push: give one signed revocation list")
	}
	c, err := client()
	if err != nil {
		return err
	}
	b, err := os.ReadFile(fs.Arg(0))
	if err != nil {
		return err
	}
	var out struct {
		List struct {
			Serial   int64  `json:"serial"`
			Signer   string `json:"signer"`
			NotAfter string `json:"notAfter"`
		} `json:"list"`
		Pushed int `json:"pushedTo"`
	}
	if err := c.do("POST", "/v1/admin/revocations", "application/json", bytes.NewReader(b), &out); err != nil {
		return fmt.Errorf("%s: %w", fs.Arg(0), err)
	}
	fmt.Fprintf(stdout, "stored    revocation list %d (signed by %s, until %s), pushed to %d connected nodes\n", out.List.Serial, out.List.Signer,
		out.List.NotAfter, out.Pushed)
	return nil
}

func revokeList(args []string, stdout, stderr io.Writer) error {
	fs := flags("revoke list", stderr)
	client := hubFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	c, err := client()
	if err != nil {
		return err
	}
	var out struct {
		Published bool `json:"published"`
		Current   *struct {
			Serial   int64                `json:"serial"`
			Signer   string               `json:"signer"`
			NotAfter string               `json:"notAfter"`
			Expired  bool                 `json:"expired"`
			Packages []revocation.Package `json:"packages"`
			Recipes  []map[string]any     `json:"recipes"`
		} `json:"current"`
		Refused string `json:"otherOwnersRefused"`
		Lists   []struct {
			Serial    int64     `json:"serial"`
			Signer    string    `json:"signer"`
			NotAfter  time.Time `json:"notAfter"`
			CreatedAt time.Time `json:"createdAt"`
		} `json:"lists"`
	}
	if err := c.do("GET", "/v1/admin/revocations", "", nil, &out); err != nil {
		return err
	}
	if !out.Published {
		fmt.Fprintln(stdout, "the hub has no revocation list (nodes apply no max-age rule)")
		return nil
	}
	if out.Current != nil {
		state := "valid"
		if out.Current.Expired {
			state = "EXPIRED"
		}
		fmt.Fprintf(stdout, "current   serial %d, signed by %s, until %s (%s)\n", out.Current.Serial, out.Current.Signer, out.Current.NotAfter, state)
		for _, p := range out.Current.Packages {
			sha := ""
			if p.ManifestSHA256 != "" {
				sha = "#" + p.ManifestSHA256
			}
			fmt.Fprintf(stdout, "  package %s@%s%s\n", p.ID, p.Version, sha)
		}
		for _, r := range out.Current.Recipes {
			fmt.Fprintf(stdout, "  recipe  %v@%v\n", r["id"], r["version"])
		}
	}
	if out.Refused != "" {
		fmt.Fprintf(stdout, "WARNING   other owners' jobs are refused: %s\n", out.Refused)
	}
	var lines []string
	for _, l := range out.Lists {
		lines = append(lines, fmt.Sprintf("%4d  signed by %s  until %s  stored %s", l.Serial, l.Signer, l.NotAfter.Format(time.RFC3339), l.CreatedAt.Format(time.RFC3339)))
	}
	if len(lines) > 0 {
		fmt.Fprintln(stdout, strings.Join(lines, "\n"))
	}
	return nil
}
