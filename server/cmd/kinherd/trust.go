// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/signing"
	"kinherd.dev/hub/server/internal/trustupdate"
	"kinherd.dev/hub/server/seed"
)

// trustCmd: kinherd trust new | sign | verify | push | list (docs/RECIPES.md, *Rotating the publisher key with a
// trust update*).
func trustCmd(s string, args []string, stdout, stderr io.Writer) error {
	switch s {
	case "new":
		return trustNew(args, stdout, stderr)
	case "sign":
		return trustSign(args, stdout, stderr)
	case "verify":
		return trustVerify(args, stdout, stderr)
	case "push":
		return trustPush(args, stdout, stderr)
	case "list":
		return trustList(args, stdout, stderr)
	}
	return fmt.Errorf("trust %s: unknown (new, sign, verify, push, list)", s)
}

func readPub(p string) (ed25519.PublicKey, error) {
	k, err := signing.ReadPublicFile(p)
	if err != nil {
		if k, err = signing.ParsePublic(p); err != nil {
			return nil, fmt.Errorf("%s: not a public key file or key", p)
		}
	}
	return k, nil
}

func trustNew(args []string, stdout, stderr io.Writer) error {
	fs := flags("trust new", stderr)
	prev := fs.Int64("prev", 0, "serial of the update this one follows (0 for the first; see kinherd trust list)")
	serial := fs.Int64("serial", 0, "this update's serial (default prev+1)")
	var adds, removes multi
	fs.Var(&adds, "add", "public key to trust: FILE.pub or base64, optionally =NAME (repeatable)")
	fs.Var(&removes, "remove", "keyId to stop trusting (repeatable)")
	threshold := fs.Int("threshold", 0, "signatures the node requires from now on (default: unchanged, 1)")
	days := fs.Int("days", trustupdate.DefaultDays, "valid for this many days (nodes offline longer must be re-paired)")
	notBefore := fs.String("not-before", "", "start of validity, e.g. 2026-11-19T00:00:00Z (default now)")
	note := fs.String("note", "", "free text shown in logs")
	out := fs.String("o", "", "output file (default stdout)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *serial == 0 {
		*serial = *prev + 1
	}
	nb := time.Now().UTC().Truncate(time.Second)
	if *notBefore != "" {
		t, err := time.Parse(trustupdate.TimeLayout, *notBefore)
		if err != nil {
			return fmt.Errorf("trust new: -not-before: want e.g. 2026-11-19T00:00:00Z")
		}
		nb = t
	}
	var add []trustupdate.Key
	for _, a := range adds {
		file, name, _ := strings.Cut(a, "=")
		k, err := readPub(file)
		if err != nil {
			return fmt.Errorf("trust new: -add %w", err)
		}
		add = append(add, trustupdate.Key{KeyID: signing.KeyID(k), PublicKey: signing.EncodePublic(k), Name: name})
	}
	doc := trustupdate.New(*serial, *prev, nb, nb.Add(time.Duration(*days)*24*time.Hour), add, removes, *threshold, *note)
	if _, err := trustupdate.FromDoc(doc); err != nil {
		return fmt.Errorf("trust new: %w", err)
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
	fmt.Fprintf(stdout, "wrote     %s (serial %d, prev %d, unsigned: run kinherd trust sign -key <a currently trusted key>)\n", *out, *serial, *prev)
	return nil
}

func trustSign(args []string, stdout, stderr io.Writer) error {
	fs := flags("trust sign", stderr)
	keyPath := fs.String("key", os.Getenv("AIGW_PUBLISHER_KEY_FILE"), "private key of a publisher key the nodes trust now (env AIGW_PUBLISHER_KEY_FILE)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *keyPath == "" || fs.NArg() == 0 {
		return errors.New("trust sign: need -key and at least one file")
	}
	priv, err := signing.ReadPrivateFile(*keyPath)
	if err != nil {
		return fmt.Errorf("trust sign: %s: %w", *keyPath, err)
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
		u, err := trustupdate.FromDoc(doc)
		if err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
		kid := signing.KeyID(priv.Public().(ed25519.PublicKey))
		for _, a := range u.Add {
			if a.KeyID == kid {
				fmt.Fprintf(stderr, "warning   %s adds key %s: its own signature does not count on nodes\n", f, kid)
			}
		}
		sig, err := trustupdate.Sign(doc, priv)
		if err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
		out, _ := json.MarshalIndent(doc, "", "  ")
		if err := os.WriteFile(f, append(out, '\n'), 0o644); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "signed    %s (serial %d, keyId %s, %d signature(s))\n", f, u.Serial, sig.KeyID, len(doc[trustupdate.SigField].([]any)))
	}
	return nil
}

// trustVerify applies the files in order to a node state made of -pub keys (and -serial), as a node would.
func trustVerify(args []string, stdout, stderr io.Writer) error {
	fs := flags("trust verify", stderr)
	var pubs multi
	fs.Var(&pubs, "pub", "a key the node trusts now: FILE.pub or base64 (repeatable)")
	dev := fs.Bool("dev", false, "the node trusts the repository's DEV seed key")
	serial := fs.Int64("serial", 0, "the node's applied serial (0: none)")
	threshold := fs.Int("threshold", 0, "the node's threshold (default 1)")
	at := fs.String("at", "", "check at this time instead of now (2026-11-19T00:00:00Z)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st := trustupdate.State{Serial: *serial, Threshold: *threshold}
	if *dev {
		pubs = append(pubs, seed.DevPublisherKey)
	}
	for _, p := range pubs {
		k, err := readPub(p)
		if err != nil {
			return fmt.Errorf("trust verify: -pub %w", err)
		}
		st.Keys = append(st.Keys, trustupdate.Key{KeyID: signing.KeyID(k), PublicKey: signing.EncodePublic(k)})
	}
	if len(st.Keys) == 0 || fs.NArg() == 0 {
		return errors.New("trust verify: need -pub (or -dev) and at least one file")
	}
	now := time.Now()
	if *at != "" {
		t, err := time.Parse(trustupdate.TimeLayout, *at)
		if err != nil {
			return errors.New("trust verify: -at: want e.g. 2026-11-19T00:00:00Z")
		}
		now = t
	}
	for _, f := range fs.Args() {
		b, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		u, err := trustupdate.Parse(b)
		if err == nil {
			var ch trustupdate.Change
			if st, ch, err = trustupdate.Apply(st, u, now); err == nil {
				fmt.Fprintf(stdout, "ok        %s (serial %d, signed by %s; added %s; removed %s)\n", f, u.Serial, strings.Join(ch.Signers, ","),
					orNone(ch.Added), orNone(ch.Removed))
				continue
			}
		}
		fmt.Fprintf(stdout, "FAIL      %s: %v\n", f, err)
		return fmt.Errorf("%s: %w", f, err)
	}
	var ids []string
	for _, k := range st.Keys {
		ids = append(ids, k.KeyID)
	}
	fmt.Fprintf(stdout, "result    serial %d, trusted %s, threshold %d\n", st.Serial, strings.Join(ids, ", "), max(st.Threshold, 1))
	return nil
}

func orNone(s []string) string {
	if len(s) == 0 {
		return "none"
	}
	return strings.Join(s, ",")
}

func trustPush(args []string, stdout, stderr io.Writer) error {
	fs := flags("trust push", stderr)
	client := hubFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return errors.New("trust push: give at least one signed trust update")
	}
	c, err := client()
	if err != nil {
		return err
	}
	for _, f := range fs.Args() {
		b, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		var out struct {
			Update struct{ Serial, Prev int64 } `json:"update"`
			Pushed int                          `json:"pushedTo"`
		}
		if err := c.do("POST", "/v1/admin/trust", "application/json", bytes.NewReader(b), &out); err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
		fmt.Fprintf(stdout, "stored    trust update %d (prev %d), pushed to %d connected nodes\n", out.Update.Serial, out.Update.Prev, out.Pushed)
	}
	return nil
}

func trustList(args []string, stdout, stderr io.Writer) error {
	fs := flags("trust list", stderr)
	client := hubFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	c, err := client()
	if err != nil {
		return err
	}
	var out struct {
		Serial  int64 `json:"serial"`
		Updates []struct {
			Serial    int64             `json:"serial"`
			Prev      int64             `json:"prev"`
			Signers   string            `json:"signers"`
			Add       []trustupdate.Key `json:"add"`
			Remove    []string          `json:"remove"`
			NotAfter  string            `json:"notAfter"`
			CreatedAt time.Time         `json:"createdAt"`
		} `json:"updates"`
		TrustedKeys []string `json:"trustedKeys"`
	}
	if err := c.do("GET", "/v1/admin/trust", "", nil, &out); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "hub trusts %s; latest trust update serial %d\n", strings.Join(out.TrustedKeys, ", "), out.Serial)
	for _, u := range out.Updates {
		var add []string
		for _, k := range u.Add {
			add = append(add, k.KeyID+map[bool]string{true: " (" + k.Name + ")", false: ""}[k.Name != ""])
		}
		fmt.Fprintf(stdout, "%4d  prev %d  signed by %s  add %s  remove %s  until %s\n", u.Serial, u.Prev, u.Signers, orNone(add), orNone(u.Remove), u.NotAfter)
	}
	return nil
}
