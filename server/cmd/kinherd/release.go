// SPDX-License-Identifier: Apache-2.0

package main

import (
	"archive/tar"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/releases"
	"kinherd.dev/hub/server/internal/signing"
)

func releaseCmd(sub string, args []string, stdout, stderr io.Writer) error {
	switch sub {
	case "manifest":
		return releaseManifest(args, stdout, stderr)
	case "push":
		return releasePush(args, stdout, stderr)
	case "list":
		return releaseList(args, stdout, stderr)
	case "sign-sums":
		return releaseSignSums(args, stdout, stderr)
	case "verify-sums":
		return releaseVerifySums(args, stdout, stderr)
	}
	return fmt.Errorf("release %s: unknown (manifest, sign-sums, verify-sums, push, list)", sub)
}

// releaseManifest writes DIR/release.json (unsigned) from the files in DIR.
func releaseManifest(args []string, stdout, stderr io.Writer) error {
	fs := flags("release manifest", stderr)
	release := fs.String("release", "", "release name, the tag (e.g. node-v0.2.0)")
	version := fs.String("version", "", "version MAJOR.MINOR.PATCH (default: the release name without node-v)")
	channel := fs.String("channel", "stable", "update channel")
	notes := fs.String("notes", "", "release notes shown to users (or -notes-file)")
	notesFile := fs.String("notes-file", "", "file with the release notes")
	versionCode := fs.Int64("version-code", 0, "the APKs' Android versionCode")
	minVersion := fs.String("min-version", "", "nodes older than this must reinstall instead of updating")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 || *release == "" {
		return errors.New("release manifest: need -release NAME and one directory")
	}
	if *version == "" {
		v := *release
		for _, p := range []string{"node-v", "v"} {
			if len(v) > len(p) && v[:len(p)] == p {
				v = v[len(p):]
				break
			}
		}
		*version = v
	}
	if *notesFile != "" {
		b, err := os.ReadFile(*notesFile)
		if err != nil {
			return err
		}
		*notes = string(b)
	}
	dir := fs.Arg(0)
	b, err := releases.Generate(dir, releases.GenerateOptions{Channel: *channel, Release: *release, Version: *version, Notes: *notes,
		VersionCode: *versionCode, MinVersion: *minVersion})
	if err != nil {
		return fmt.Errorf("release manifest: %w", err)
	}
	out := filepath.Join(dir, releases.ManifestName)
	if err := os.WriteFile(out, b, 0o644); err != nil {
		return err
	}
	m, _, _ := releases.Parse(b)
	fmt.Fprintf(stdout, "wrote     %s (release %s, version %s, channel %s, %d files; unsigned: kinherd sign -key K.key %s)\n", out, m.Release, m.Version,
		m.Channel, len(m.Artifacts), out)
	return nil
}

// releaseSignSums writes DIR/SHA256SUMS.sig (docs/UPDATES.md, "Signed SHA256SUMS") and lists it in DIR/release.json,
// which must then be signed (again).
func releaseSignSums(args []string, stdout, stderr io.Writer) error {
	fs := flags("release sign-sums", stderr)
	keyPath := fs.String("key", os.Getenv("AIGW_PUBLISHER_KEY_FILE"), "private key file from kinherd keygen (env AIGW_PUBLISHER_KEY_FILE)")
	add := fs.Bool("append", false, "keep the signatures by other keys already in SHA256SUMS.sig (dual signing during a key rotation)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *keyPath == "" || fs.NArg() != 1 {
		return errors.New("release sign-sums: need -key and one release directory (SHA256SUMS + release.json)")
	}
	priv, err := signing.ReadPrivateFile(*keyPath)
	if err != nil {
		return fmt.Errorf("release sign-sums: %s: %w", *keyPath, err)
	}
	dir := fs.Arg(0)
	changed, err := releases.SignSumsDir(dir, func(r string, sums []byte) (signing.Signature, error) { return signing.SignSums(r, sums, priv) }, *add)
	if err != nil {
		return fmt.Errorf("release sign-sums: %w", err)
	}
	fmt.Fprintf(stdout, "signed    %s (keyId %s)\n", filepath.Join(dir, releases.SumsSigName), signing.KeyID(priv.Public().(ed25519.PublicKey)))
	if changed {
		fmt.Fprintf(stdout, "listed    it in %s, which is now unsigned: kinherd sign -key K.key %s\n", filepath.Join(dir, releases.ManifestName),
			filepath.Join(dir, releases.ManifestName))
	}
	return nil
}

// releaseVerifySums checks DIR/SHA256SUMS.sig with the given keys, and DIR/SHA256SUMS against DIR's files.
func releaseVerifySums(args []string, stdout, stderr io.Writer) error {
	fs := flags("release verify-sums", stderr)
	var pubs multi
	fs.Var(&pubs, "pub", "trusted public key file or base64 key (repeatable)")
	dev := fs.Bool("dev", false, "also trust the repository's DEV seed key")
	release := fs.String("release", "", "the release it must be (default: the one release.json names)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	kr, err := keyringOf(pubs, *dev)
	if err != nil {
		return fmt.Errorf("release verify-sums: %w", err)
	}
	if kr.Len() == 0 || fs.NArg() != 1 {
		return errors.New("release verify-sums: need -pub (or -dev) and one release directory")
	}
	dir := fs.Arg(0)
	sums, err := os.ReadFile(filepath.Join(dir, releases.SumsName))
	if err != nil {
		return err
	}
	sig, err := os.ReadFile(filepath.Join(dir, releases.SumsSigName))
	if err != nil {
		return err
	}
	rel := *release
	if rel == "" {
		b, err := os.ReadFile(filepath.Join(dir, releases.ManifestName))
		if err != nil {
			return fmt.Errorf("release verify-sums: no -release and %w", err)
		}
		m, _, err := releases.Parse(b)
		if err != nil {
			return err
		}
		rel = m.Release
	}
	kids, err := kr.VerifySums(rel, sums, sig)
	if err != nil {
		return fmt.Errorf("release verify-sums: %w", err)
	}
	list, err := releases.ParseSums(sums)
	if err != nil {
		return err
	}
	checked := 0
	for name, want := range list {
		p := filepath.Join(dir, name)
		if _, err := os.Stat(p); err != nil {
			continue
		}
		got, err := fileSHA256(p)
		if err != nil {
			return err
		}
		if got != want {
			return fmt.Errorf("release verify-sums: signature ok, but %s has sha256 %s, SHA256SUMS says %s", name, got, want)
		}
		checked++
	}
	fmt.Fprintf(stdout, "ok        %s (release %s, keyIds %s, %d of %d files sha256 ok)\n", filepath.Join(dir, releases.SumsSigName), rel,
		strings.Join(kids, ", "), checked, len(list))
	return nil
}

func releasePush(args []string, stdout, stderr io.Writer) error {
	fs := flags("release push", stderr)
	client := hubFlags(fs)
	replace := fs.Bool("replace", false, "overwrite the release if the hub already has it")
	latest := fs.Bool("latest", false, "make it the channel's latest even if its version is not the newest")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("release push: give one release directory (release.json signed + its files)")
	}
	dir := fs.Arg(0)
	b, err := os.ReadFile(filepath.Join(dir, releases.ManifestName))
	if err != nil {
		return fmt.Errorf("release push: %w", err)
	}
	m, doc, err := releases.Parse(b)
	if err != nil {
		return err
	}
	if _, ok := doc["signature"]; !ok {
		return errors.New("release push: release.json is not signed (kinherd sign -key K.key " + filepath.Join(dir, releases.ManifestName) + ")")
	}
	if err := releases.CheckDir(m, dir); err != nil {
		return fmt.Errorf("release push: %w", err)
	}
	c, err := client()
	if err != nil {
		return err
	}
	// only the files the manifest lists (and the manifest) go up
	names := []string{releases.ManifestName}
	for _, a := range m.Artifacts {
		names = append(names, a.Name)
	}
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(tarFiles(dir, names, pw)) }()
	path := "/v1/admin/releases/" + m.Release
	q := ""
	if *replace {
		q += "&replace=1"
	}
	if *latest {
		q += "&latest=1"
	}
	if q != "" {
		path += "?" + q[1:]
	}
	var out struct {
		Release struct {
			Release, Version, Channel, KeyID string
			Size                             int64
		} `json:"release"`
		Channels map[string]string `json:"channels"`
	}
	start := time.Now()
	if err := c.do("POST", path, "application/x-tar", pr, &out); err != nil {
		return err
	}
	r := out.Release
	fmt.Fprintf(stdout, "stored    %s %s on %s (%.1f MB, keyId %s) in %s; channel %s → %s\n", r.Release, r.Version, c.base, float64(r.Size)/(1<<20),
		r.KeyID, time.Since(start).Round(time.Millisecond), r.Channel, out.Channels[r.Channel])
	return nil
}

func releaseList(args []string, stdout, stderr io.Writer) error {
	fs := flags("release list", stderr)
	client := hubFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	c, err := client()
	if err != nil {
		return err
	}
	var out struct {
		Releases []struct {
			Release, Version, Channel, KeyID string
			Size                             int64
			UploadedAt                       time.Time
		} `json:"releases"`
		Channels map[string]string `json:"channels"`
	}
	if err := c.do("GET", "/v1/admin/releases", "", nil, &out); err != nil {
		return err
	}
	for _, r := range out.Releases {
		mark := ""
		if out.Channels[r.Channel] == r.Release {
			mark = " (latest)"
		}
		fmt.Fprintf(stdout, "%-20s %-10s %-8s %7.1f MB  keyId %s  %s%s\n", r.Release, r.Version, r.Channel, float64(r.Size)/(1<<20), r.KeyID,
			r.UploadedAt.Format(time.RFC3339), mark)
	}
	return nil
}

// tarFiles streams the named files of dir as a tar archive.
func tarFiles(dir string, names []string, w io.Writer) error {
	tw := tar.NewWriter(w)
	for _, n := range names {
		f, err := os.Open(filepath.Join(dir, n))
		if err != nil {
			return err
		}
		fi, err := f.Stat()
		if err == nil && !fi.Mode().IsRegular() {
			err = fmt.Errorf("%s is not a regular file", n)
		}
		if err == nil {
			err = tw.WriteHeader(&tar.Header{Name: n, Mode: 0o644, Size: fi.Size(), ModTime: fi.ModTime(), Typeflag: tar.TypeReg})
		}
		if err == nil {
			_, err = io.Copy(tw, f)
		}
		f.Close()
		if err != nil {
			return err
		}
	}
	return tw.Close()
}
