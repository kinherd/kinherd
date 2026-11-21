// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
)

// kinherd export --owner ID [-no-history] > file   the account's aigw-export-v1 file (docs/ACCOUNTS.md)
// kinherd import FILE                               create the account on this hub; prints its new keys and enrolment link
func exportCmd(args []string, stdout, stderr io.Writer) error {
	fs := flags("export", stderr)
	client := hubFlags(fs)
	owner := fs.Int64("owner", 0, "the account's owner id (\"owner\" in GET /v1/admin/accounts)")
	noHistory := fs.Bool("no-history", false, "leave out daily usage and account events")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *owner <= 0 {
		return errors.New("export: -owner is required")
	}
	c, err := client()
	if err != nil {
		return err
	}
	path := "/v1/admin/accounts/" + strconv.FormatInt(*owner, 10) + "/export"
	if *noHistory {
		path += "?history=0"
	}
	req, err := http.NewRequest("GET", c.base+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 4<<10))
		return &apiError{res.StatusCode, "", strings.TrimSpace(string(b))}
	}
	_, err = io.Copy(stdout, res.Body)
	return err
}

func importCmd(args []string, stdout, stderr io.Writer) error {
	fs := flags("import", stderr)
	client := hubFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("import: give one aigw-export-v1 file (- for stdin)")
	}
	var body []byte
	var err error
	if fs.Arg(0) == "-" {
		body, err = io.ReadAll(io.LimitReader(os.Stdin, 16<<20+1))
	} else {
		body, err = os.ReadFile(fs.Arg(0))
	}
	if err != nil {
		return err
	}
	c, err := client()
	if err != nil {
		return err
	}
	var out struct {
		Account struct {
			Owner  int64  `json:"owner"`
			Handle string `json:"handle"`
		} `json:"account"`
		Keys []struct {
			Name, Secret string
		} `json:"keys"`
		Enrolment struct {
			Code, Link, ExpiresAt string
		} `json:"enrolment"`
		Nodes int      `json:"nodesAwaitingPairing"`
		Notes []string `json:"notes"`
	}
	if err := c.do("POST", "/v1/admin/import", "application/json", bytes.NewReader(body), &out); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "account   %s (owner %d)\n", out.Account.Handle, out.Account.Owner)
	link := out.Enrolment.Link
	if link == "" {
		link = "/account/enrol?code=" + out.Enrolment.Code + " (on the hub's public URL)"
	}
	fmt.Fprintf(stdout, "enrol     %s\n          one passkey, once, until %s: send it to the account's owner\n", link, out.Enrolment.ExpiresAt)
	for _, k := range out.Keys {
		fmt.Fprintf(stdout, "key       %-32s %s\n", k.Name, k.Secret)
	}
	if len(out.Keys) > 0 {
		fmt.Fprintln(stdout, "          new secrets, shown once: replace the old ones in the clients")
	}
	fmt.Fprintf(stdout, "devices   %d awaiting pairing (they keep their device keys; pins stay valid)\n", out.Nodes)
	for _, n := range out.Notes {
		fmt.Fprintf(stdout, "note      %s\n", n)
	}
	return nil
}
