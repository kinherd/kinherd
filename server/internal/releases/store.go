// SPDX-License-Identifier: Apache-2.0

package releases

import (
	"archive/tar"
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
	"sort"
	"strings"
	"sync"
	"time"

	"kinherd.dev/hub/server/internal/signing"
)

var (
	ErrNotFound = errors.New("no such release or file")
	ErrTampered = errors.New("a stored release file was changed after upload")
	ErrExists   = errors.New("this release is already stored (releases are immutable; delete it first, or push with replace)")
)

const (
	channelsName = "channels.json"
	indexName    = ".index.json"
)

// Release is a stored release.
type Release struct {
	Manifest
	KeyID      string    `json:"keyId"`
	UploadedAt time.Time `json:"uploadedAt"`
	Size       int64     `json:"size"`
	raw        []byte
	manStat    os.FileInfo // release.json when it was verified: a change on disk forces a new verification
	sumsBy     []string    // the trusted signers of SHA256SUMS.sig when it was verified (none: no signed SHA256SUMS)
}

// Raw is release.json exactly as signed.
func (r *Release) Raw() []byte { return r.raw }

// Store keeps releases under dir: dir/<release>/{release.json, files…}, dir/channels.json (latest per channel).
type Store struct {
	dir      string
	keys     *signing.Keyring
	maxFile  int64
	maxTotal int64

	mu    sync.Mutex // commits, deletes, channel pointer
	cache map[string]*Release
}

// New opens (creating) the store. maxFile and maxTotal bound one upload (0: 1 GB per file, 4 GB in all).
func New(dir string, keys *signing.Keyring, maxFile, maxTotal int64) (*Store, error) {
	if maxFile <= 0 {
		maxFile = 1 << 30
	}
	if maxTotal <= 0 {
		maxTotal = 4 << 30
	}
	if err := os.MkdirAll(filepath.Join(dir, ".tmp"), 0o750); err != nil {
		return nil, fmt.Errorf("releases: %w", err)
	}
	// Leftovers of interrupted uploads. A release set aside by an interrupted replace goes back (CommitNamed).
	if ents, err := os.ReadDir(filepath.Join(dir, ".tmp")); err == nil {
		for _, e := range ents {
			tmp := filepath.Join(dir, ".tmp", e.Name())
			if name, ok := strings.CutPrefix(e.Name(), "old@"); ok {
				if err := os.Rename(tmp, filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrExist) {
					continue // kept for the next start
				}
			}
			_ = os.RemoveAll(tmp)
		}
	}
	return &Store{dir: dir, keys: keys, maxFile: maxFile, maxTotal: maxTotal, cache: map[string]*Release{}}, nil
}

func (s *Store) Dir() string { return s.dir }

// Upload is a release being received into a staging directory.
type Upload struct {
	s     *Store
	tmp   string
	files map[string]File
	total int64
}

// File is a received file.
type File struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

func (s *Store) Begin() (*Upload, error) {
	tmp, err := os.MkdirTemp(filepath.Join(s.dir, ".tmp"), "up-")
	if err != nil {
		return nil, fmt.Errorf("releases: %w", err)
	}
	return &Upload{s: s, tmp: tmp, files: map[string]File{}}, nil
}

func (u *Upload) Abort() { _ = os.RemoveAll(u.tmp) }

// Add stores one file of the upload.
func (u *Upload) Add(name string, r io.Reader) error {
	if !FileRe.MatchString(name) {
		return fmt.Errorf("%w: file name %q (plain names only: [A-Za-z0-9._-], no paths, not hidden)", ErrInvalid, name)
	}
	if _, dup := u.files[name]; dup {
		return fmt.Errorf("%w: %s given twice", ErrInvalid, name)
	}
	if len(u.files) >= MaxFiles+1 {
		return fmt.Errorf("%w: at most %d files", ErrInvalid, MaxFiles+1)
	}
	limit := u.s.maxFile
	if left := u.s.maxTotal - u.total; left < limit {
		limit = left
	}
	if name == ManifestName {
		limit = MaxManifest
	}
	f, err := os.OpenFile(filepath.Join(u.tmp, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(r, limit+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if n > limit {
		return fmt.Errorf("%w: %s makes the upload too large (%d MB per file, %d MB in all)", ErrInvalid, name, u.s.maxFile>>20, u.s.maxTotal>>20)
	}
	u.total += n
	u.files[name] = File{Name: name, Size: n, SHA256: hex.EncodeToString(h.Sum(nil))}
	return nil
}

// AddArchive reads a tar or tar.gz of the release directory (top-level files, or one top-level directory).
func (u *Upload) AddArchive(r io.Reader) error {
	br := bufio.NewReaderSize(r, 1024)
	head, _ := br.Peek(512)
	var tr *tar.Reader
	switch {
	case len(head) >= 2 && head[0] == 0x1f && head[1] == 0x8b:
		zr, err := gzip.NewReader(br)
		if err != nil {
			return fmt.Errorf("%w: gzip: %v", ErrInvalid, err)
		}
		defer zr.Close()
		tr = tar.NewReader(zr)
	case len(head) >= 262 && string(head[257:262]) == "ustar":
		tr = tar.NewReader(br)
	default:
		return fmt.Errorf("%w: not a tar or tar.gz archive", ErrInvalid)
	}
	prefix := ""
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("%w: tar: %v", ErrInvalid, err)
		}
		name := strings.TrimPrefix(filepath.ToSlash(h.Name), "./")
		base := filepath.Base(name)
		if h.Typeflag == tar.TypeDir || h.Typeflag == tar.TypeXGlobalHeader || strings.HasPrefix(base, ".") || name == "" {
			continue
		}
		if h.Typeflag != tar.TypeReg {
			return fmt.Errorf("%w: tar entry %q is not a regular file", ErrInvalid, h.Name)
		}
		parts := strings.Split(name, "/")
		switch {
		case len(parts) == 1 && (prefix == "" || prefix == "-"):
			prefix = "-"
		case len(parts) == 2 && prefix != "-" && (prefix == "" || prefix == parts[0]):
			prefix = parts[0]
		default:
			return fmt.Errorf("%w: tar entry %q: top-level files, or files in one top-level directory", ErrInvalid, h.Name)
		}
		if err := u.Add(parts[len(parts)-1], tr); err != nil {
			return err
		}
	}
}

// Commit verifies the signed manifest and every file against it and stores the release atomically. The
// channel's latest pointer moves to it when its version is newer than the current one (or latest is set). A
// non-empty name must be the release the manifest names.
func (u *Upload) CommitNamed(name string, replace, latest bool) (*Release, error) {
	defer u.Abort()
	if _, ok := u.files[ManifestName]; !ok {
		return nil, fmt.Errorf("%w: %s (the signed manifest) is missing", ErrInvalid, ManifestName)
	}
	raw, err := os.ReadFile(filepath.Join(u.tmp, ManifestName))
	if err != nil {
		return nil, err
	}
	m, kid, err := Verify(u.s.keys, raw)
	if err != nil {
		return nil, err
	}
	if name != "" && m.Release != name {
		return nil, fmt.Errorf("%w: uploaded as %s, but the signed manifest is release %s", ErrInvalid, name, m.Release)
	}
	var size int64
	for _, a := range m.Artifacts {
		got, ok := u.files[a.Name]
		if !ok {
			return nil, fmt.Errorf("%w: %s, listed in the manifest, is missing", ErrInvalid, a.Name)
		}
		if got.SHA256 != a.SHA256 || got.Size != a.Size {
			return nil, fmt.Errorf("%w: %s has sha256 %s (%d bytes), the signed manifest says %s (%d bytes)", ErrInvalid, a.Name, got.SHA256, got.Size, a.SHA256, a.Size)
		}
		size += got.Size
	}
	for name := range u.files {
		if _, ok := m.Artifact(name); !ok && name != ManifestName {
			return nil, fmt.Errorf("%w: unexpected file %s (every file must be listed, with its sha256, in the signed manifest)", ErrInvalid, name)
		}
	}
	if _, ok := m.Artifact(SumsSigName); ok {
		// a signed SHA256SUMS must be signed by a key this hub trusts, for this release, and agree with the manifest
		if _, ok := m.Artifact(SumsName); !ok {
			return nil, fmt.Errorf("%w: %s without %s", ErrInvalid, SumsSigName, SumsName)
		}
		sums, err := os.ReadFile(filepath.Join(u.tmp, SumsName))
		if err != nil {
			return nil, err
		}
		sig, err := os.ReadFile(filepath.Join(u.tmp, SumsSigName))
		if err != nil {
			return nil, err
		}
		if _, err := VerifySums(u.s.keys, m, sums, sig); err != nil {
			return nil, err
		}
	}
	rel := &Release{Manifest: *m, KeyID: kid, UploadedAt: time.Now().UTC().Truncate(time.Second), Size: size, raw: raw}
	idx, _ := json.Marshal(struct {
		KeyID      string    `json:"keyId"`
		UploadedAt time.Time `json:"uploadedAt"`
	}{kid, rel.UploadedAt})
	if err := os.WriteFile(filepath.Join(u.tmp, indexName), idx, 0o640); err != nil {
		return nil, err
	}
	s := u.s
	s.mu.Lock()
	defer s.mu.Unlock()
	dst := filepath.Join(s.dir, m.Release)
	if _, err := os.Lstat(dst); err == nil {
		if !replace {
			return nil, ErrExists
		}
		if err := swap(u.tmp, dst, filepath.Join(s.dir, ".tmp", "old@"+m.Release)); err != nil {
			return nil, err
		}
	} else if err := os.Rename(u.tmp, dst); err != nil {
		return nil, err
	}
	delete(s.cache, m.Release)
	ch, _ := s.channels()
	cur := ch[m.Channel]
	if cur == "" || latest || cur == m.Release {
		ch[m.Channel] = m.Release
	} else if c, err := s.get(cur); err != nil || CompareVersions(m.Version, c.Version) > 0 {
		ch[m.Channel] = m.Release
	}
	if err := s.saveChannels(ch); err != nil {
		return rel, err
	}
	return rel, nil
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

func (s *Store) channels() (map[string]string, error) {
	out := map[string]string{}
	b, err := os.ReadFile(filepath.Join(s.dir, channelsName))
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return map[string]string{}, err
	}
	return out, nil
}

func (s *Store) saveChannels(ch map[string]string) error {
	b, _ := json.MarshalIndent(ch, "", "  ")
	tmp, err := os.CreateTemp(filepath.Join(s.dir, ".tmp"), "channels-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(s.dir, channelsName))
}

// Channels is channel → latest release.
func (s *Store) Channels() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ch, _ := s.channels()
	return ch
}

// Get loads a stored release (its manifest is re-verified on first load: a file edited on disk is refused).
func (s *Store) Get(release string) (*Release, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.get(release)
}

func (s *Store) get(release string) (*Release, error) {
	if !ReleaseRe.MatchString(release) {
		return nil, ErrNotFound
	}
	dir := filepath.Join(s.dir, release)
	if r, ok := s.cache[release]; ok {
		if fi, err := os.Lstat(filepath.Join(dir, ManifestName)); err == nil && sameStat(fi, r.manStat) && s.trustedNow(r) {
			return r, nil
		}
		delete(s.cache, release) // release.json changed (or vanished), or a signer is no longer trusted: verify it again
	}
	if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
		return nil, ErrNotFound
	}
	manPath := filepath.Join(dir, ManifestName)
	fi, err := os.Lstat(manPath)
	if err != nil || !fi.Mode().IsRegular() {
		return nil, ErrNotFound
	}
	raw, err := os.ReadFile(manPath)
	if err != nil {
		return nil, ErrNotFound
	}
	m, kid, err := Verify(s.keys, raw)
	if err != nil {
		return nil, fmt.Errorf("releases: %s: %w", release, err)
	}
	if m.Release != release {
		return nil, fmt.Errorf("releases: %s: the manifest names release %s", release, m.Release)
	}
	r := &Release{Manifest: *m, KeyID: kid, raw: raw, manStat: fi}
	if _, ok := m.Artifact(SumsSigName); ok { // a signed SHA256SUMS must still verify with a trusted key
		sums, err1 := os.ReadFile(filepath.Join(dir, SumsName))
		sig, err2 := os.ReadFile(filepath.Join(dir, SumsSigName))
		if err1 != nil || err2 != nil {
			return nil, fmt.Errorf("releases: %s: %w", release, ErrTampered)
		}
		by, err := VerifySums(s.keys, m, sums, sig)
		if err != nil {
			return nil, fmt.Errorf("releases: %s: %w", release, err)
		}
		r.sumsBy = by
	}
	if b, err := os.ReadFile(filepath.Join(dir, indexName)); err == nil {
		var idx struct {
			UploadedAt time.Time `json:"uploadedAt"`
		}
		_ = json.Unmarshal(b, &idx)
		r.UploadedAt = idx.UploadedAt
	}
	for _, a := range m.Artifacts {
		r.Size += a.Size
	}
	s.cache[release] = r
	return r, nil
}

// trustedNow: the manifest's signer, and (with a signed SHA256SUMS) one of its signers, are trusted now.
func (s *Store) trustedNow(r *Release) bool {
	if !s.keys.Has(r.KeyID) {
		return false
	}
	if _, ok := r.Artifact(SumsSigName); !ok {
		return true
	}
	for _, id := range r.sumsBy {
		if s.keys.Has(id) {
			return true
		}
	}
	return false
}

// Flush forgets every cached verification (the trusted keys changed).
func (s *Store) Flush() {
	s.mu.Lock()
	s.cache = map[string]*Release{}
	s.mu.Unlock()
}

func sameStat(a, b os.FileInfo) bool {
	return b != nil && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime()) && os.SameFile(a, b)
}

// ReadVerified reads a (small) file of a stored release for the hub to use itself (install.sh, which it templates
// and serves): release.json is read again and its signature checked against the trusted keys, and the file must
// match the sha256 and size the signed manifest lists. Anything else is refused, so a file changed on /data after
// the upload is never served.
func (s *Store) ReadVerified(release, name string, max int64) ([]byte, *Release, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !FileRe.MatchString(name) || name == ManifestName {
		return nil, nil, ErrNotFound
	}
	delete(s.cache, release) // always verify the manifest again from disk
	r, err := s.get(release)
	if err != nil {
		return nil, nil, err
	}
	a, ok := r.Artifact(name)
	if !ok {
		return nil, nil, ErrNotFound
	}
	if a.Size > max {
		return nil, nil, fmt.Errorf("releases: %s/%s is larger than %d bytes", release, name, max)
	}
	p := filepath.Join(s.dir, release, name)
	fi, err := os.Lstat(p)
	if err != nil || !fi.Mode().IsRegular() {
		return nil, nil, ErrNotFound
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, nil, ErrNotFound
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, nil, err
	}
	sum := sha256.Sum256(b)
	if int64(len(b)) != a.Size || hex.EncodeToString(sum[:]) != a.SHA256 {
		return nil, nil, fmt.Errorf("%w: %s/%s on disk does not match the signed manifest (sha256 %s, %d bytes)", ErrTampered, release, name,
			hex.EncodeToString(sum[:]), len(b))
	}
	return b, r, nil
}

// Latest is the newest release of a channel.
func (s *Store) Latest(channel string) (*Release, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ch, _ := s.channels()
	name := ch[channel]
	if name == "" {
		return nil, ErrNotFound
	}
	return s.get(name)
}

// SetLatest points channel at a stored release of that channel (promote, or roll the channel back).
func (s *Store) SetLatest(channel, release string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.get(release)
	if err != nil {
		return err
	}
	if r.Channel != channel {
		return fmt.Errorf("%w: %s is a %s release, not %s", ErrInvalid, release, r.Channel, channel)
	}
	ch, _ := s.channels()
	ch[channel] = release
	return s.saveChannels(ch)
}

// List is every stored release, newest version first.
func (s *Store) List() ([]*Release, error) {
	ents, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	var out []*Release
	for _, e := range ents {
		if !e.IsDir() || !ReleaseRe.MatchString(e.Name()) {
			continue
		}
		if r, err := s.Get(e.Name()); err == nil {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return CompareVersions(out[i].Version, out[j].Version) > 0 })
	return out, nil
}

// Delete removes a release; a channel that pointed at it falls back to its newest remaining release.
func (s *Store) Delete(release string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.get(release)
	if err != nil {
		return err
	}
	old := filepath.Join(s.dir, ".tmp", "del-"+release)
	if err := os.Rename(filepath.Join(s.dir, release), old); err != nil {
		return err
	}
	_ = os.RemoveAll(old)
	delete(s.cache, release)
	ch, _ := s.channels()
	if ch[r.Channel] == release {
		delete(ch, r.Channel)
		ents, _ := os.ReadDir(s.dir)
		var best *Release
		for _, e := range ents {
			if !e.IsDir() || !ReleaseRe.MatchString(e.Name()) {
				continue
			}
			if o, err := s.get(e.Name()); err == nil && o.Channel == r.Channel && (best == nil || CompareVersions(o.Version, best.Version) > 0) {
				best = o
			}
		}
		if best != nil {
			ch[r.Channel] = best.Release
		}
	}
	return s.saveChannels(ch)
}

// Open opens a file of a stored release for serving: only files the signed manifest lists (or release.json),
// regular files only (a symlink is refused, so nothing outside the store can be reached).
func (s *Store) Open(release, name string) (*os.File, Artifact, *Release, error) {
	r, err := s.Get(release)
	if err != nil {
		return nil, Artifact{}, nil, ErrNotFound
	}
	var a Artifact
	if name == ManifestName {
		sum := sha256.Sum256(r.raw)
		a = Artifact{Name: name, Kind: "manifest", SHA256: hex.EncodeToString(sum[:]), Size: int64(len(r.raw))}
	} else {
		var ok bool
		if a, ok = r.Artifact(name); !ok || !FileRe.MatchString(name) {
			return nil, Artifact{}, nil, ErrNotFound
		}
	}
	p := filepath.Join(s.dir, release, name)
	fi, err := os.Lstat(p)
	if err != nil || !fi.Mode().IsRegular() {
		return nil, Artifact{}, nil, ErrNotFound
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, Artifact{}, nil, ErrNotFound
	}
	if st, err := f.Stat(); err != nil || !os.SameFile(st, fi) || (name != ManifestName && st.Size() != a.Size) {
		f.Close()
		return nil, Artifact{}, nil, ErrNotFound
	}
	return f, a, r, nil
}
