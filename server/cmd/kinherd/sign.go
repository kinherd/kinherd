// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"kinherd.dev/hub/server/internal/packages"
	"kinherd.dev/hub/server/internal/recipe"
	"kinherd.dev/hub/server/internal/releases"
	"kinherd.dev/hub/server/internal/signing"
	"kinherd.dev/hub/server/seed"
)

func keygen(args []string, stdout, stderr io.Writer) error {
	fs := flags("keygen", stderr)
	out := fs.String("out", ".", "directory for the key files")
	name := fs.String("name", "publisher", "file name stem: NAME.key and NAME.pub")
	force := fs.Bool("force", false, "overwrite existing files")
	if err := fs.Parse(args); err != nil {
		return err
	}
	pub, priv, err := signing.GenerateKey()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(*out, 0o700); err != nil {
		return err
	}
	keyPath, pubPath := filepath.Join(*out, *name+".key"), filepath.Join(*out, *name+".pub")
	flag := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	if !*force {
		flag |= os.O_EXCL
	}
	kid := signing.KeyID(pub)
	write := func(p, content string, mode os.FileMode) error {
		f, err := os.OpenFile(p, flag, mode)
		if err != nil {
			return err
		}
		if _, err := f.WriteString(content); err != nil {
			f.Close()
			return err
		}
		return f.Close()
	}
	if err := write(keyPath, "# aigw Ed25519 publisher key "+kid+" (SECRET: base64 seed)\n"+signing.EncodePrivate(priv)+"\n", 0o600); err != nil {
		return err
	}
	if err := write(pubPath, signing.EncodePublic(pub)+"\n", 0o644); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "keyId     %s\npublic    %s\nwrote     %s (secret, mode 600) and %s\n", kid, signing.EncodePublic(pub), keyPath, pubPath)
	fmt.Fprintf(stdout, "trust it  hub: trust.publisherKeys / AIGW_PUBLISHER_KEYS; nodes: their trusted publisher keys\n")
	return nil
}

func sign(args []string, stdout, stderr io.Writer) error {
	fs := flags("sign", stderr)
	keyPath := fs.String("key", os.Getenv("AIGW_PUBLISHER_KEY_FILE"), "private key file from kinherd keygen (env AIGW_PUBLISHER_KEY_FILE)")
	out := fs.String("o", "", "write the signed file here instead of in place (one input only)")
	hash := fs.Bool("hash", false, "manifest.json: first set sha256, output.labelsSha256 and files[] from the files beside it (not *.md)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *keyPath == "" || fs.NArg() == 0 {
		return errors.New("sign: need -key and at least one file")
	}
	if *out != "" && fs.NArg() != 1 {
		return errors.New("sign: -o works with one file")
	}
	priv, err := signing.ReadPrivateFile(*keyPath)
	if err != nil {
		return fmt.Errorf("sign: %s: %w", *keyPath, err)
	}
	for _, f := range fs.Args() {
		b, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		if filepath.Base(f) == releases.ManifestName {
			m, _, err := releases.Parse(b)
			if err != nil {
				return fmt.Errorf("%s: %w", f, err)
			}
			if err := releases.CheckDir(m, filepath.Dir(f)); err != nil {
				return fmt.Errorf("%s: refusing to sign: %w", f, err)
			}
		} else if filepath.Base(f) != packages.ManifestName {
			r, err := recipe.Parse(b)
			if err == nil {
				err = r.CheckNew() // as the hub at the upload
			}
			if err != nil {
				return fmt.Errorf("%s: %w", f, err)
			}
		} else if *hash {
			if b, err = hashManifest(f, b); err != nil {
				return fmt.Errorf("%s: %w", f, err)
			}
		}
		signed, sig, err := recipe.SignDocument(b, priv)
		if err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
		if filepath.Base(f) == packages.ManifestName { // as the hub at the upload
			if _, _, err := packages.Verify(signing.NewKeyring(priv.Public().(ed25519.PublicKey)), signed); err != nil {
				return fmt.Errorf("%s: %w", f, err)
			}
			if _, _, err := checkFiles(f, signed); err != nil {
				return fmt.Errorf("%s: %w", f, err)
			}
		}
		dst := f
		if *out != "" {
			dst = *out
		}
		if err := os.WriteFile(dst, signed, 0o644); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "signed    %s (keyId %s)\n", dst, sig.KeyID)
	}
	return nil
}

func verify(args []string, stdout, stderr io.Writer) error {
	fs := flags("verify", stderr)
	var pubs multi
	fs.Var(&pubs, "pub", "trusted public key file or base64 key (repeatable)")
	dev := fs.Bool("dev", false, "also trust the repository's DEV seed key")
	if err := fs.Parse(args); err != nil {
		return err
	}
	kr, err := keyringOf(pubs, *dev)
	if err != nil {
		return fmt.Errorf("verify: %w", err)
	}
	if kr.Len() == 0 || fs.NArg() == 0 {
		return errors.New("verify: need -pub (or -dev) and at least one file")
	}
	failed := 0
	for _, f := range fs.Args() {
		if err := verifyFile(f, kr, stdout); err != nil {
			fmt.Fprintf(stdout, "FAIL      %s: %v\n", f, err)
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d files failed verification", failed, fs.NArg())
	}
	return nil
}

// keyringOf is the keys given with -pub (files or base64), plus the DEV seed key with -dev.
func keyringOf(pubs []string, dev bool) (*signing.Keyring, error) {
	kr := signing.NewKeyring()
	for _, p := range pubs {
		k, err := readPub(p)
		if err != nil {
			return nil, fmt.Errorf("-pub %w", err)
		}
		kr.Add(k)
	}
	if dev {
		k, err := signing.ParsePublic(seed.DevPublisherKey)
		if err != nil {
			return nil, err
		}
		kr.Add(k)
	}
	return kr, nil
}

func verifyFile(f string, kr *signing.Keyring, stdout io.Writer) error {
	b, err := os.ReadFile(f)
	if err != nil {
		return err
	}
	kid, err := recipe.VerifyDocument(b, kr)
	if err != nil {
		return err
	}
	if filepath.Base(f) == releases.ManifestName {
		m, _, err := releases.Parse(b)
		if err != nil {
			return fmt.Errorf("signature ok, but %w", err)
		}
		if err := releases.CheckDir(m, filepath.Dir(f)); err != nil {
			return fmt.Errorf("signature ok, but %w", err)
		}
		fmt.Fprintf(stdout, "ok        %s (keyId %s, release %s %s, %d files sha256 ok)\n", f, kid, m.Release, m.Version, len(m.Artifacts))
		return nil
	}
	if filepath.Base(f) == packages.ManifestName {
		checked, all, err := checkFiles(f, b)
		if err != nil {
			return fmt.Errorf("signature ok, but %w", err)
		}
		fmt.Fprintf(stdout, "ok        %s (keyId %s, %d of %d files sha256 ok)\n", f, kid, checked, all)
		return nil
	} else if _, err := recipe.Parse(b); err != nil {
		return fmt.Errorf("signature ok, but %w", err)
	}
	fmt.Fprintf(stdout, "ok        %s (keyId %s)\n", f, kid)
	return nil
}

// checkFiles compares the files beside the manifest f with its checksums, and counts them. A file that is not there is
// no fault: a manifest may be signed or verified alone.
func checkFiles(f string, manifest []byte) (checked, all int, err error) {
	want, err := manifestHashes(manifest)
	if err != nil {
		return 0, 0, err
	}
	for name, sum := range want {
		p := filepath.Join(filepath.Dir(f), name)
		if _, err := os.Stat(p); err != nil {
			continue
		}
		got, err := fileSHA256(p)
		if err != nil {
			return 0, 0, err
		}
		if got != sum {
			return 0, 0, fmt.Errorf("%s has sha256 %s, the manifest says %s", name, got, sum)
		}
		checked++
	}
	return checked, len(want), nil
}

func fileSHA256(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// manifestHashes is every file a manifest covers → its sha256 (sha256, output.labelsSha256, files[]).
func manifestHashes(b []byte) (map[string]string, error) {
	var m struct {
		File   string `json:"file"`
		SHA256 string `json:"sha256"`
		Output struct {
			Labels       string `json:"labels"`
			LabelsSha256 string `json:"labelsSha256"`
		} `json:"output"`
		Files []struct{ Name, SHA256 string } `json:"files"`
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	out := map[string]string{}
	if m.File != "" {
		out[m.File] = m.SHA256
	}
	if m.Output.Labels != "" && m.Output.LabelsSha256 != "" {
		out[m.Output.Labels] = m.Output.LabelsSha256
	}
	for _, f := range m.Files {
		out[f.Name] = f.SHA256
	}
	return out, nil
}

// hashManifest fills sha256, output.labelsSha256 and files[] (every regular, non-hidden file beside the
// manifest except *.md notes) from disk.
func hashManifest(path string, b []byte) ([]byte, error) {
	v, err := signing.Decode(b)
	if err != nil {
		return nil, err
	}
	doc, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("manifest must be a JSON object")
	}
	dir := filepath.Dir(path)
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var files []any
	sums := map[string]string{}
	for _, e := range ents {
		n := e.Name()
		if !e.Type().IsRegular() || n == "manifest.json" || n[0] == '.' || strings.HasSuffix(strings.ToLower(n), ".md") {
			continue
		}
		sum, err := fileSHA256(filepath.Join(dir, n))
		if err != nil {
			return nil, err
		}
		sums[n] = sum
		files = append(files, map[string]any{"name": n, "sha256": sum})
	}
	file, _ := doc["file"].(string)
	if sums[file] == "" {
		return nil, fmt.Errorf("the model file %q is not beside the manifest", file)
	}
	doc["sha256"] = sums[file]
	if out, ok := doc["output"].(map[string]any); ok {
		if l, _ := out["labels"].(string); l != "" {
			if sums[l] == "" {
				return nil, fmt.Errorf("the labels file %q is not beside the manifest", l)
			}
			out["labelsSha256"] = sums[l]
		}
	}
	doc["files"] = files
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
