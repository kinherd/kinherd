// SPDX-License-Identifier: Apache-2.0

// Package packages is the hub's model package store (docs/RECIPES.md, "Packages"): signed model packages
// (docs/MODEL_PACKAGE.md) kept under <dir>/<id>/<version>/, each verified before it is stored (Ed25519 signature
// over the manifest, SHA-256 of the model file), and served to nodes with ETag = SHA-256 and Range support.
//
// Layout of one stored version:
//
//	<dir>/<id>/<version>/manifest.json    as uploaded (signed)
//	<dir>/<id>/<version>/<file>.tflite    the model, sha256 checked against the manifest
//	<dir>/<id>/<version>/labels.txt       optional, named by output.labels, sha256 in output.labelsSha256
//	<dir>/<id>/<version>/<other files>    listed in files[] with their sha256
//	<dir>/<id>/<version>/.index.json      written by the hub: per-file size and sha256, signer, upload time
package packages

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"kinherd.dev/hub/server/internal/compute"
	"kinherd.dev/hub/server/internal/signing"
)

// Errors callers map to HTTP statuses.
var (
	ErrNotFound = errors.New("no such package")
	ErrExists   = errors.New("this package version is already stored (versions are immutable; delete it first)")
	ErrInvalid  = errors.New("invalid package")
)

var (
	idRe      = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	versionRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,63}$`)
	fileRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	shaRe     = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// ManifestName is the manifest's file name.
const ManifestName = "manifest.json"

const indexName = ".index.json"

// File is one stored file.
type File struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Package is one stored package version.
type Package struct {
	ID         string          `json:"id"`
	Version    string          `json:"version"`
	Name       string          `json:"name,omitempty"`
	Task       string          `json:"task,omitempty"`
	Files      []File          `json:"files"`
	Size       int64           `json:"size"`
	KeyID      string          `json:"keyId"`
	UploadedAt time.Time       `json:"uploadedAt"`
	Manifest   json.RawMessage `json:"manifest"`
}

// File returns the named file's entry.
func (p *Package) File(name string) (File, bool) {
	for _, f := range p.Files {
		if f.Name == name {
			return f, true
		}
	}
	return File{}, false
}

// Store is a package directory. Safe for concurrent use.
type Store struct {
	dir     string
	keys    *signing.Keyring
	maxFile int64
	mu      sync.Mutex // serialises commits and deletes
}

// New opens (creating) dir. keys are the trusted publisher keys; maxFileBytes bounds each file (0 = 4 GB).
func New(dir string, keys *signing.Keyring, maxFileBytes int64) (*Store, error) {
	if maxFileBytes <= 0 {
		maxFileBytes = 4 << 30
	}
	if err := os.MkdirAll(filepath.Join(dir, ".tmp"), 0o750); err != nil {
		return nil, fmt.Errorf("packages: %w", err)
	}
	// Leftovers of interrupted uploads. A version set aside by an interrupted replace goes back (Commit).
	if ents, err := os.ReadDir(filepath.Join(dir, ".tmp")); err == nil {
		for _, e := range ents {
			tmp := filepath.Join(dir, ".tmp", e.Name())
			if f := strings.Split(e.Name(), "@"); len(f) == 3 && f[0] == "old" {
				if err := os.Rename(tmp, filepath.Join(dir, f[1], f[2])); err != nil && !errors.Is(err, os.ErrExist) {
					continue // kept for the next start
				}
			}
			_ = os.RemoveAll(tmp)
		}
	}
	return &Store{dir: dir, keys: keys, maxFile: maxFileBytes}, nil
}

// Dir is the store's root.
func (s *Store) Dir() string { return s.dir }

// Upload collects the files of one package before it is verified and committed.
type Upload struct {
	s     *Store
	tmp   string
	files map[string]File
}

// Begin starts an upload in a fresh temporary directory.
func (s *Store) Begin() (*Upload, error) {
	tmp, err := os.MkdirTemp(filepath.Join(s.dir, ".tmp"), "up-")
	if err != nil {
		return nil, fmt.Errorf("packages: %w", err)
	}
	return &Upload{s: s, tmp: tmp, files: map[string]File{}}, nil
}

// Abort discards the upload.
func (u *Upload) Abort() { _ = os.RemoveAll(u.tmp) }

// Add stores one file, hashing it on the way. Names are plain file names (a leading directory is the caller's
// to strip); hidden files and duplicates are refused.
func (u *Upload) Add(name string, r io.Reader) error {
	if !fileRe.MatchString(name) {
		return fmt.Errorf("%w: file name %q (plain names only: [A-Za-z0-9._-], no paths, not hidden)", ErrInvalid, name)
	}
	if _, dup := u.files[name]; dup {
		return fmt.Errorf("%w: %s given twice", ErrInvalid, name)
	}
	if len(u.files) >= 16 {
		return fmt.Errorf("%w: at most 16 files", ErrInvalid)
	}
	f, err := os.OpenFile(filepath.Join(u.tmp, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(r, u.s.maxFile+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if n > u.s.maxFile {
		return fmt.Errorf("%w: %s is larger than %d MB", ErrInvalid, name, u.s.maxFile>>20)
	}
	u.files[name] = File{Name: name, Size: n, SHA256: hex.EncodeToString(h.Sum(nil))}
	return nil
}

// manifestView is what the hub reads from a manifest (the node validates the rest).
type manifestView struct {
	Schema  int    `json:"schema"`
	ID      string `json:"id"`
	Version string `json:"version"`
	Name    string `json:"name"`
	Task    string `json:"task"`
	File    string `json:"file"`
	SHA256  string `json:"sha256"`
	Output  struct {
		Labels       string `json:"labels"`
		LabelsSha256 string `json:"labelsSha256"`
	} `json:"output"`
	Files []struct {
		Name   string `json:"name"`
		SHA256 string `json:"sha256"`
	} `json:"files"`
	// Estimator metadata (docs/MODEL_PACKAGE.md "compute"): optional, covered by the signature like every field.
	MemoryMB     int           `json:"memoryMB"`
	Runtime      string        `json:"runtime"`
	Accelerators []string      `json:"accelerators"`
	Compute      *compute.Meta `json:"compute"`
}

// hashes is every file the manifest covers → its signed SHA-256: the model (sha256), the labels
// (output.labelsSha256) and each files[] entry. Conflicting hashes for one name are an error.
func (m manifestView) hashes() (map[string]string, []string) {
	out := map[string]string{}
	var errs []string
	add := func(name, sum, where string) {
		if old, ok := out[name]; ok && old != sum {
			errs = append(errs, fmt.Sprintf("%s: sha256 of %s differs from another field", where, name))
			return
		}
		out[name] = sum
	}
	add(m.File, m.SHA256, "sha256")
	if m.Output.LabelsSha256 != "" {
		add(m.Output.Labels, m.Output.LabelsSha256, "output.labelsSha256")
	}
	for i, f := range m.Files {
		if !fileRe.MatchString(f.Name) || f.Name == ManifestName {
			errs = append(errs, fmt.Sprintf("files[%d].name: a plain file name other than manifest.json", i))
			continue
		}
		if !shaRe.MatchString(f.SHA256) {
			errs = append(errs, fmt.Sprintf("files[%d].sha256: 64 lowercase hex characters", i))
			continue
		}
		add(f.Name, f.SHA256, fmt.Sprintf("files[%d]", i))
	}
	return out, errs
}

// Verify checks a manifest's signature against the trusted keys, and its fields; it returns the view and keyId.
func Verify(keys *signing.Keyring, manifest []byte) (manifestView, string, error) {
	var m manifestView
	if len(manifest) > 64<<10 {
		return m, "", fmt.Errorf("%w: manifest.json is larger than 64 KB", ErrInvalid)
	}
	if err := json.Unmarshal(manifest, &m); err != nil {
		return m, "", fmt.Errorf("%w: manifest.json: %v", ErrInvalid, err)
	}
	var errs []string
	if m.Schema != 1 {
		errs = append(errs, "schema: must be 1")
	}
	if !idRe.MatchString(m.ID) {
		errs = append(errs, "id: must match "+idRe.String())
	}
	if !versionRe.MatchString(m.Version) || m.Version == "." || m.Version == ".." {
		errs = append(errs, "version: [A-Za-z0-9._+-]{1,64} (used as a directory name)")
	}
	if !fileRe.MatchString(m.File) || m.File == ManifestName {
		errs = append(errs, "file: a plain file name")
	}
	if !shaRe.MatchString(m.SHA256) {
		errs = append(errs, "sha256: 64 lowercase hex characters")
	}
	if m.Output.Labels != "" && (!fileRe.MatchString(m.Output.Labels) || m.Output.Labels == ManifestName || m.Output.Labels == m.File) {
		errs = append(errs, "output.labels: a plain file name")
	}
	if m.Output.LabelsSha256 != "" && (m.Output.Labels == "" || !shaRe.MatchString(m.Output.LabelsSha256)) {
		errs = append(errs, "output.labelsSha256: 64 lowercase hex characters, with output.labels")
	}
	if err := m.Compute.Validate(); err != nil {
		errs = append(errs, err.Error())
	}
	if len(errs) == 0 {
		hs, herrs := m.hashes()
		errs = append(errs, herrs...)
		if _, ok := hs[m.Output.Labels]; m.Output.Labels != "" && !ok {
			errs = append(errs, "output.labelsSha256 (or a files[] entry for "+m.Output.Labels+"): required, so the signature covers the labels")
		}
	}
	if len(errs) > 0 {
		return m, "", fmt.Errorf("%w: manifest.json: %s", ErrInvalid, strings.Join(errs, "; "))
	}
	kid, err := keys.VerifyJSON(manifest)
	if err != nil {
		return m, kid, fmt.Errorf("%w: manifest signature: %v", ErrInvalid, err)
	}
	return m, kid, nil
}

// Commit verifies the upload (signature, fields, model sha256, no stray files) and moves it into place. With replace an
// existing version is overwritten; otherwise it is ErrExists.
func (u *Upload) Commit(replace bool) (*Package, error) {
	defer u.Abort()
	if _, ok := u.files[ManifestName]; !ok {
		return nil, fmt.Errorf("%w: manifest.json is missing", ErrInvalid)
	}
	manifest, err := os.ReadFile(filepath.Join(u.tmp, ManifestName))
	if err != nil {
		return nil, err
	}
	m, kid, err := Verify(u.s.keys, manifest)
	if err != nil {
		return nil, err
	}
	if err := checkNew(manifest); err != nil {
		return nil, err
	}

	want, _ := m.hashes() // validated by Verify
	for name, sum := range want {
		got, ok := u.files[name]
		if !ok {
			return nil, fmt.Errorf("%w: %s, named by the manifest, is missing", ErrInvalid, name)
		}
		if got.SHA256 != sum {
			return nil, fmt.Errorf("%w: %s has sha256 %s, the manifest says %s", ErrInvalid, name, got.SHA256, sum)
		}
	}
	var files []File
	var size int64
	for name, f := range u.files {
		if _, ok := want[name]; !ok && name != ManifestName {
			return nil, fmt.Errorf("%w: unexpected file %s (every file must be listed, with its sha256, in the signed manifest)", ErrInvalid, name)
		}
		files = append(files, f)
		size += f.Size
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
	p := &Package{ID: m.ID, Version: m.Version, Name: m.Name, Task: m.Task, Files: files, Size: size, KeyID: kid,
		UploadedAt: time.Now().UTC().Truncate(time.Second), Manifest: json.RawMessage(manifest)}
	idx, _ := json.MarshalIndent(indexFile{Files: files, KeyID: kid, UploadedAt: p.UploadedAt}, "", "  ")
	if err := os.WriteFile(filepath.Join(u.tmp, indexName), idx, 0o640); err != nil {
		return nil, err
	}
	u.s.mu.Lock()
	defer u.s.mu.Unlock()
	dst := filepath.Join(u.s.dir, m.ID, m.Version)
	if _, err := os.Stat(dst); err == nil {
		if !replace {
			return nil, ErrExists
		}
		if err := swap(u.tmp, dst, filepath.Join(u.s.dir, ".tmp", "old@"+m.ID+"@"+m.Version)); err != nil {
			return nil, err
		}
		return p, nil
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return nil, err
	}
	if err := os.Rename(u.tmp, dst); err != nil {
		return nil, err
	}
	return p, nil
}

// swap puts the directory tmp in the place of dst, which waits at old meanwhile. When tmp cannot be moved, dst comes back.
func swap(tmp, dst, old string) error {
	_ = os.RemoveAll(old)
	if err := os.Rename(dst, old); err != nil {
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		return errors.Join(err, os.Rename(old, dst))
	}
	_ = os.RemoveAll(old)
	return nil
}

type indexFile struct {
	Files      []File    `json:"files"`
	KeyID      string    `json:"keyId"`
	UploadedAt time.Time `json:"uploadedAt"`
}

// Get loads one stored version.
func (s *Store) Get(id, version string) (*Package, error) {
	if !idRe.MatchString(id) || !versionRe.MatchString(version) || version == "." || version == ".." {
		return nil, ErrNotFound
	}
	dir := filepath.Join(s.dir, id, version)
	ib, err := os.ReadFile(filepath.Join(dir, indexName))
	if err != nil {
		return nil, ErrNotFound
	}
	var idx indexFile
	if err := json.Unmarshal(ib, &idx); err != nil {
		return nil, fmt.Errorf("packages: %s/%s: corrupt index: %w", id, version, err)
	}
	manifest, err := os.ReadFile(filepath.Join(dir, ManifestName))
	if err != nil {
		return nil, ErrNotFound
	}
	var m manifestView
	_ = json.Unmarshal(manifest, &m)
	p := &Package{ID: id, Version: version, Name: m.Name, Task: m.Task, Files: idx.Files, KeyID: idx.KeyID, UploadedAt: idx.UploadedAt,
		Manifest: json.RawMessage(manifest)}
	for _, f := range p.Files {
		p.Size += f.Size
	}
	return p, nil
}

// List returns every stored version, by id then version.
func (s *Store) List() ([]*Package, error) {
	ids, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	var out []*Package
	for _, d := range ids {
		if !d.IsDir() || !idRe.MatchString(d.Name()) {
			continue
		}
		vs, err := os.ReadDir(filepath.Join(s.dir, d.Name()))
		if err != nil {
			continue
		}
		for _, v := range vs {
			if p, err := s.Get(d.Name(), v.Name()); err == nil {
				out = append(out, p)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ID != out[j].ID {
			return out[i].ID < out[j].ID
		}
		return out[i].Version < out[j].Version
	})
	return out, nil
}

// Open opens one stored file for reading.
func (s *Store) Open(id, version, name string) (*os.File, File, error) {
	p, err := s.Get(id, version)
	if err != nil {
		return nil, File{}, err
	}
	f, ok := p.File(name)
	if !ok {
		return nil, File{}, ErrNotFound
	}
	fh, err := os.Open(filepath.Join(s.dir, id, version, f.Name))
	if err != nil {
		return nil, File{}, ErrNotFound
	}
	return fh, f, nil
}

// Delete removes one stored version (and the id directory when it was the last).
func (s *Store) Delete(id, version string) error {
	if _, err := s.Get(id, version); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.RemoveAll(filepath.Join(s.dir, id, version)); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(s.dir, id)) // fails while other versions remain
	return nil
}

// AddArchive adds every regular file of a tar, tar.gz or zip archive to the upload. A single top-level directory
// common to all entries (clip-l14-336/manifest.json) is stripped; other paths are refused. The archive type is
// detected from its first bytes. zip archives are spooled to a temporary file first (zip needs random access).
func (u *Upload) AddArchive(r io.Reader) error {
	br := bufio.NewReaderSize(r, 1024)
	head, _ := br.Peek(512)
	switch {
	case len(head) >= 4 && string(head[:4]) == "PK\x03\x04":
		return u.addZip(br)
	case len(head) >= 2 && head[0] == 0x1f && head[1] == 0x8b:
		zr, err := gzip.NewReader(br)
		if err != nil {
			return fmt.Errorf("%w: gzip: %v", ErrInvalid, err)
		}
		defer zr.Close()
		return u.addTar(zr)
	case len(head) >= 262 && string(head[257:262]) == "ustar":
		return u.addTar(br)
	}
	return fmt.Errorf("%w: not a tar, tar.gz or zip archive", ErrInvalid)
}

// stripper removes the one allowed top-level directory.
type stripper struct{ prefix string }

func (s *stripper) name(p string) (string, error) {
	p = strings.TrimPrefix(filepath.ToSlash(p), "./")
	parts := strings.Split(p, "/")
	switch len(parts) {
	case 1:
		if s.prefix != "" && s.prefix != "-" {
			return "", fmt.Errorf("%w: archive mixes top-level files and a directory", ErrInvalid)
		}
		s.prefix = "-" // only top-level files from now on
		return parts[0], nil
	case 2:
		if s.prefix == "" {
			s.prefix = parts[0]
		}
		if s.prefix == "-" {
			return "", fmt.Errorf("%w: archive mixes top-level files and a directory", ErrInvalid)
		}
		if s.prefix != parts[0] {
			return "", fmt.Errorf("%w: archive entries must share one top-level directory (%s, %s)", ErrInvalid, s.prefix, parts[0])
		}
		return parts[1], nil
	}
	return "", fmt.Errorf("%w: archive entry %q is nested too deep", ErrInvalid, p)
}

func skipEntry(name string) bool {
	base := filepath.Base(name)
	return strings.HasPrefix(base, ".") || strings.HasPrefix(name, "__MACOSX/")
}

func (u *Upload) addTar(r io.Reader) error {
	tr := tar.NewReader(r)
	var st stripper
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("%w: tar: %v", ErrInvalid, err)
		}
		if h.Typeflag == tar.TypeDir || h.Typeflag == tar.TypeXGlobalHeader || skipEntry(h.Name) {
			continue
		}
		if h.Typeflag != tar.TypeReg {
			return fmt.Errorf("%w: tar entry %q is not a regular file", ErrInvalid, h.Name)
		}
		name, err := st.name(h.Name)
		if err != nil {
			return err
		}
		if err := u.Add(name, tr); err != nil {
			return err
		}
	}
}

func (u *Upload) addZip(r io.Reader) error {
	spool, err := os.CreateTemp(filepath.Join(u.s.dir, ".tmp"), "zip-")
	if err != nil {
		return err
	}
	defer func() { spool.Close(); os.Remove(spool.Name()) }()
	n, err := io.Copy(spool, io.LimitReader(r, 4*u.s.maxFile+1))
	if err != nil {
		return err
	}
	zr, err := zip.NewReader(spool, n)
	if err != nil {
		return fmt.Errorf("%w: zip: %v", ErrInvalid, err)
	}
	var st stripper
	for _, f := range zr.File {
		if f.FileInfo().IsDir() || skipEntry(f.Name) {
			continue
		}
		if !f.Mode().IsRegular() {
			return fmt.Errorf("%w: zip entry %q is not a regular file", ErrInvalid, f.Name)
		}
		name, err := st.name(f.Name)
		if err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return fmt.Errorf("%w: zip: %v", ErrInvalid, err)
		}
		err = u.Add(name, rc)
		rc.Close()
		if err != nil {
			return err
		}
	}
	return nil
}
