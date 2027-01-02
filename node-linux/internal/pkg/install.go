// SPDX-License-Identifier: Apache-2.0

package pkg

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"kinherd.dev/hub/node-linux/internal/trust"
)

// Size limits, as on Android.
const (
	MaxManifest = 64 << 10
	MaxLabels   = 8 << 20
	MaxModel    = 4 << 30
	MaxChat     = 8 << 30 // the model file of a chat package
	MaxLora     = 1 << 30
	spareDisk   = 1 << 30 // stays free beside a model, its adapter and labels come out of it
	stampName   = ".verified"
)

// Package is a verified, installed package.
type Package struct {
	Dir      string
	Manifest *Manifest
	SignedBy string // keyId, "" when unsigned
	// ManifestSHA256 is the SHA-256 of the signed manifest.json as loaded ("" when unsigned); the node reports
	// it, so the hub can tell the package is the one in its store.
	ManifestSHA256 string
	Labels         []string // classifiers
}

// maxModel is the largest model file m may name.
func (m *Manifest) maxModel() int64 {
	if m.Task == TaskChat {
		return MaxChat
	}
	return MaxModel
}

// ModelPath is the model file.
func (p *Package) ModelPath() string { return filepath.Join(p.Dir, p.Manifest.File) }

// LoraPath is a chat package's adapter file.
func (p *Package) LoraPath() string { return filepath.Join(p.Dir, p.Manifest.LLM.Lora) }

// Load checks the package in dir: manifest schema, id = directory name, the publisher signature (a package
// signed by a trusted key must verify, one naming a key the node does not trust is refused; with requireSig
// unsigned packages are refused too), the SHA-256 of the model and of a chat package's adapter (cached in .verified and
// .verified-lora as "sha256 size mtimeMs") and the labels' signed hash.
func Load(dir string, keys *trust.Keyring, requireSig bool) (*Package, error) {
	b, err := readLimited(filepath.Join(dir, ManifestName), MaxManifest)
	if err != nil {
		return nil, err
	}
	doc, err := trust.ParseObject(b)
	if err != nil {
		return nil, fmt.Errorf("manifest.json: not valid JSON: %w", err)
	}
	m, err := ParseManifest(doc)
	if err != nil {
		return nil, fmt.Errorf("manifest.json: %w", err)
	}
	if m.ID != filepath.Base(dir) {
		return nil, fmt.Errorf("manifest id %q does not match the directory %q", m.ID, filepath.Base(dir))
	}
	p := &Package{Dir: dir, Manifest: m}
	kid, err := keys.Verify(doc)
	switch {
	case err == nil:
		p.SignedBy, p.ManifestSHA256 = kid, sha(b)
	case errors.Is(err, trust.ErrUnsigned):
		if requireSig {
			return nil, fmt.Errorf("%w (%v)", ErrNotSigned, err)
		}
	case errors.Is(err, trust.ErrUnknownKey): // names a key this node does not trust: refused whatever requireSig says
		return nil, fmt.Errorf("%w (%v)", ErrNotSigned, err)
	default:
		return nil, fmt.Errorf("manifest.json: %w", err)
	}
	if err := checkHash(dir, m.File, m.SHA256, stampName); err != nil {
		return nil, err
	}
	if l := m.LLM; l.Lora != "" {
		if err := checkHash(dir, l.Lora, l.LoraSHA256, stampName+"-lora"); err != nil {
			return nil, err
		}
	}
	if m.Output.Labels != "" {
		lb, err := readLimited(filepath.Join(dir, m.Output.Labels), MaxLabels)
		if err != nil {
			return nil, err
		}
		if want := m.LabelsSigned(); want != "" && sha(lb) != want {
			return nil, fmt.Errorf("%s: sha256 mismatch", m.Output.Labels)
		} else if want == "" && requireSig {
			return nil, fmt.Errorf("%s: not covered by the signed manifest (needs output.labelsSha256 or a files[] entry)", m.Output.Labels)
		}
		for _, l := range strings.Split(strings.TrimRight(string(lb), "\n"), "\n") {
			p.Labels = append(p.Labels, strings.TrimRight(l, "\r"))
		}
	}
	return p, nil
}

// checkHash checks file of the package in dir; stampFile there keeps what was checked.
func checkHash(dir, file, want, stampFile string) error {
	path := filepath.Join(dir, file)
	st, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	stamp := fmt.Sprintf("%s %d %d", want, st.Size(), st.ModTime().UnixMilli())
	if b, err := os.ReadFile(filepath.Join(dir, stampFile)); err == nil && strings.TrimSpace(string(b)) == stamp {
		return nil
	}
	got, err := hashFile(path)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("%s: sha256 mismatch (manifest %s…, file %s…)", file, want[:12], got[:12])
	}
	_ = os.WriteFile(filepath.Join(dir, stampFile), []byte(stamp), 0o600)
	return nil
}

// Scan loads every package under root; rejected maps directory → reason.
func Scan(root string, keys *trust.Keyring, requireSig bool) (pkgs []*Package, rejected map[string]string) {
	rejected = map[string]string{}
	ents, _ := os.ReadDir(root)
	for _, e := range ents {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		p, err := Load(filepath.Join(root, e.Name()), keys, requireSig)
		if err != nil {
			rejected[e.Name()] = err.Error()
			continue
		}
		pkgs = append(pkgs, p)
	}
	return pkgs, rejected
}

// Recover cleans up an interrupted install: staging directories are deleted, and a package moved aside
// (.old-<id>-<n>) is put back when the new one never arrived.
func Recover(root string) {
	ents, _ := os.ReadDir(root)
	for _, e := range ents {
		n := e.Name()
		switch {
		case !e.IsDir():
		case strings.HasPrefix(n, ".staging-"):
			os.RemoveAll(filepath.Join(root, n))
		case strings.HasPrefix(n, ".old-"):
			id := n[5:]
			if i := strings.LastIndexByte(id, '-'); i > 0 {
				id = id[:i]
			}
			target := filepath.Join(root, id)
			if _, err := os.Stat(target); id != "" && os.IsNotExist(err) {
				if os.Rename(filepath.Join(root, n), target) == nil {
					continue
				}
			}
			os.RemoveAll(filepath.Join(root, n))
		}
	}
}

// Installer downloads packages from the hub (GET {hub}/v1/packages/<id>/<version>/<file>, node token).
type Installer struct {
	HTTP  *http.Client
	Base  string // hub base URL, e.g. https://ai.example.org
	Token string
	Root  string // installed packages: <Root>/<id>/
	Keys  *trust.Keyring
	// Free says what is free on the disk of dir, in bytes (nil: not checked).
	Free func(dir string) (free, total uint64, err error)
}

// Install installs id@version; changed is false when exactly that signed manifest is already installed.
func (in *Installer) Install(ctx context.Context, id, version string) (changed bool, note string, err error) {
	mfBytes, _, err := in.fetch(ctx, id, version, ManifestName, MaxManifest)
	if err != nil {
		return false, "", err
	}
	doc, kid, err := in.Keys.VerifyJSON(mfBytes)
	if err != nil {
		return false, "", fmt.Errorf("manifest.json %w", err)
	}
	m, err := ParseManifest(doc)
	if err != nil {
		return false, "", fmt.Errorf("manifest.json: %w", err)
	}
	if m.ID != id || m.Version != version {
		return false, "", fmt.Errorf("manifest.json is %s v%s, expected %s v%s", m.ID, m.Version, id, version)
	}
	target := filepath.Join(in.Root, id)
	if sameInstalled(target, doc, in.Keys) {
		return false, id + " v" + version + " already installed", nil
	}
	if err := os.MkdirAll(in.Root, 0o700); err != nil {
		return false, "", err
	}
	staging := filepath.Join(in.Root, ".staging-"+id+"-"+strconv.FormatInt(time.Now().UnixNano(), 10))
	defer os.RemoveAll(staging)
	dir := filepath.Join(staging, id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, "", err
	}
	if err := os.WriteFile(filepath.Join(dir, ManifestName), mfBytes, 0o600); err != nil {
		return false, "", err
	}
	if _, err := in.download(ctx, id, version, m.File, filepath.Join(dir, m.File), m.maxModel(), spareDisk, m.SHA256); err != nil {
		return false, "", err
	}
	if l := m.LLM; l.Lora != "" {
		if _, err := in.download(ctx, id, version, l.Lora, filepath.Join(dir, l.Lora), MaxLora, 0, l.LoraSHA256); err != nil {
			return false, "", err
		}
	}
	if m.Output.Labels != "" {
		want := m.LabelsSigned()
		// the label list must be covered by the publisher signature, exactly as the hub requires on upload
		if want == "" {
			return false, "", fmt.Errorf("%s: not covered by the signed manifest (needs output.labelsSha256 or a files[] entry)", m.Output.Labels)
		}
		if _, err := in.download(ctx, id, version, m.Output.Labels, filepath.Join(dir, m.Output.Labels), MaxLabels, 0, want); err != nil {
			return false, "", err
		}
	}
	if _, err := Load(dir, in.Keys, true); err != nil { // the same checks the registry will run
		return false, "", fmt.Errorf("package invalid: %w", err)
	}
	if err := swap(dir, target); err != nil {
		return false, "", err
	}
	return true, fmt.Sprintf("installed %s v%s (signed by %s)", id, version, kid), nil
}

func sameInstalled(target string, doc map[string]any, keys *trust.Keyring) bool {
	b, err := os.ReadFile(filepath.Join(target, ManifestName))
	if err != nil {
		return false
	}
	cur, err := trust.ParseObject(b)
	if err != nil {
		return false
	}
	c1, e1 := trust.Canonical(cur)
	c2, e2 := trust.Canonical(doc)
	if e1 != nil || e2 != nil || !bytes.Equal(c1, c2) {
		return false
	}
	_, err = Load(target, keys, true)
	return err == nil
}

func swap(dir, target string) error {
	var old string
	if _, err := os.Stat(target); err == nil {
		old = filepath.Join(filepath.Dir(target), ".old-"+filepath.Base(target)+"-"+strconv.FormatInt(time.Now().UnixNano(), 10))
		if err := os.Rename(target, old); err != nil {
			return err
		}
	}
	if err := os.Rename(dir, target); err != nil {
		if old != "" {
			_ = os.Rename(old, target)
		}
		return err
	}
	if old != "" {
		os.RemoveAll(old)
	}
	return nil
}

func (in *Installer) url(id, version, file string) string {
	return strings.TrimRight(in.Base, "/") + "/v1/packages/" + url.PathEscape(id) + "/" + url.PathEscape(version) + "/" + url.PathEscape(file)
}

func (in *Installer) get(ctx context.Context, id, version, file string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, in.url(id, version, file), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+in.Token)
	r, err := in.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s: download failed: %w", file, err)
	}
	if r.StatusCode != 200 {
		r.Body.Close()
		hint := ""
		switch r.StatusCode {
		case 404:
			hint = " (package not on the hub)"
		case 401, 403:
			hint = " (node token refused)"
		}
		return nil, fmt.Errorf("%s: hub answered HTTP %d%s", file, r.StatusCode, hint)
	}
	return r, nil
}

func (in *Installer) fetch(ctx context.Context, id, version, file string, max int64) ([]byte, string, error) {
	r, err := in.get(ctx, id, version, file)
	if err != nil {
		return nil, "", err
	}
	defer r.Body.Close()
	if r.ContentLength > max {
		return nil, "", fmt.Errorf("%s: larger than %d bytes", file, max)
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, max+1))
	if err != nil {
		return nil, "", fmt.Errorf("%s: download failed: %w", file, err)
	}
	if int64(len(b)) > max {
		return nil, "", fmt.Errorf("%s: larger than %d bytes", file, max)
	}
	return b, ETagSHA(r.Header.Get("ETag")), nil
}

// download streams file to dest while hashing; checks the hub's ETag (when it is a SHA-256) and wantSHA. With spare it
// writes nothing unless the disk has room for the file and that many bytes more (syscall.ENOSPC).
func (in *Installer) download(ctx context.Context, id, version, file, dest string, max, spare int64, wantSHA string) (string, error) {
	r, err := in.get(ctx, id, version, file)
	if err != nil {
		return "", err
	}
	defer r.Body.Close()
	if r.ContentLength > max {
		return "", fmt.Errorf("%s: larger than %d bytes", file, max)
	}
	if spare > 0 && in.Free != nil {
		if free, _, err := in.Free(filepath.Dir(dest)); err == nil && r.ContentLength > 0 && free < uint64(r.ContentLength+spare) {
			return "", fmt.Errorf("%s: %w: it needs %d MB plus %d MB to spare, %d MB is free", file, syscall.ENOSPC, (r.ContentLength+1<<20-1)>>20, spare>>20, free>>20)
		}
	}
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(r.Body, max+1))
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", fmt.Errorf("%s: download failed: %w", file, err)
	}
	if n > max {
		return "", fmt.Errorf("%s: larger than %d bytes", file, max)
	}
	got := hex.EncodeToString(h.Sum(nil))
	if et := ETagSHA(r.Header.Get("ETag")); et != "" && et != got {
		return "", fmt.Errorf("%s: does not match the hub's ETag (%s… vs %s…)", file, et[:12], got[:12])
	}
	if wantSHA != "" && wantSHA != got {
		return "", fmt.Errorf("%s: sha256 mismatch (signed %s…, downloaded %s…)", file, wantSHA[:12], got[:12])
	}
	return got, nil
}

// ETagSHA is the SHA-256 inside an ETag ("<hex>", W/"<hex>", sha256:<hex>), or "".
func ETagSHA(h string) string {
	v := strings.TrimSpace(h)
	v = strings.TrimPrefix(v, "W/")
	v = strings.ToLower(strings.ReplaceAll(v, `"`, ""))
	v = strings.TrimPrefix(v, "sha256:")
	if hex64Re.MatchString(v) {
		return v
	}
	return ""
}

func readLimited(path string, max int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("%s: larger than %d bytes", filepath.Base(path), max)
	}
	return b, nil
}

func sha(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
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
