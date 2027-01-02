// SPDX-License-Identifier: Apache-2.0

package server

// The hub distributes node installs and updates itself (docs/UPDATES.md): public, read-only, rate limited per
// client IP, on the public listener and on the LAN listener:
//
//	GET /install.sh                       the latest release's installer, defaulting to this hub
//	GET /downloads/<release>/<file>       a file of a stored release (only files its signed manifest lists)
//	GET /downloads/latest/<file>[?channel=] 302 to that file of the channel's latest release (stable links for
//	                                      the website; "latest" is reserved and cannot be a release name)
//	GET /updates/manifest.json[?channel=] the signed update manifest of the channel's latest release
//
// Admin (the admin key): GET /v1/admin/releases, POST /v1/admin/releases/<release> (tar, tar.gz or multipart;
// accepted only with a release.json signed by a trusted publisher key whose sha256 covers every file),
// DELETE /v1/admin/releases/<release>, POST /v1/admin/releases/<release>/latest (point its channel at it).

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/releases"
)

const defaultChannel = "stable"

func (s *Server) releaseRoutes(mux *http.ServeMux, lan bool) {
	mux.HandleFunc("/install.sh", s.installScript(lan))
	mux.HandleFunc("/downloads/", s.downloads)
	mux.HandleFunc("/updates/", s.updates)
}

func (s *Server) relStore(w http.ResponseWriter) *releases.Store {
	if s.rels == nil {
		apierr.Write(w, apierr.Unavailable, "the release store is not available (see the hub log)")
	}
	return s.rels
}

// publicLimit applies a per-IP window to the public release endpoints.
func (s *Server) publicLimit(w http.ResponseWriter, r *http.Request, bucket string, limit int) bool {
	if ok, wait := s.pubLimit.allow(bucket+":"+ipBucket(info(r).ip), limit, 10*time.Minute); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(wait))
		apierr.Write(w, apierr.RateLimited, "too many downloads from this address; try again later")
		return false
	}
	return true
}

func getOnly(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		notAllowed(w, "GET, HEAD", false)
		return false
	}
	return true
}

func releaseContentType(name string) string {
	switch {
	case strings.HasSuffix(name, ".apk"):
		return "application/vnd.android.package-archive"
	case strings.HasSuffix(name, ".json"):
		return "application/json"
	case strings.HasSuffix(name, ".sh"), name == "SHA256SUMS", strings.HasSuffix(name, ".txt"):
		return "text/plain; charset=utf-8"
	}
	return "application/octet-stream"
}

// downloads serves GET /downloads/<release>/<file>. Nothing else under /downloads exists: no listings.
func (s *Server) downloads(w http.ResponseWriter, r *http.Request) {
	if !getOnly(w, r) {
		return
	}
	st := s.relStore(w)
	if st == nil || !s.publicLimit(w, r, "dl", s.cfg.Releases.DownloadsPer10Min) {
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/downloads/")
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || !releases.ReleaseRe.MatchString(parts[0]) || !releases.FileRe.MatchString(parts[1]) ||
		path.Clean(r.URL.Path) != r.URL.Path {
		apierr.Write(w, apierr.NotFound, "not found")
		return
	}
	if parts[0] == latestAlias {
		s.latestDownload(w, r, st, parts[1])
		return
	}
	f, a, _, err := st.Open(parts[0], parts[1])
	if err != nil {
		apierr.Write(w, apierr.NotFound, "not found")
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		apierr.Write(w, apierr.Internal, "stat failed")
		return
	}
	longTransfer(w, 2*time.Hour)
	h := w.Header()
	h.Set("Content-Type", releaseContentType(a.Name))
	h.Set("ETag", `"`+a.SHA256+`"`)
	h.Set("X-Content-SHA256", a.SHA256)
	h.Set("Cache-Control", "public, max-age=31536000, immutable") // versioned path: never changes
	if strings.HasSuffix(a.Name, ".apk") {
		h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": a.Name}))
	}
	http.ServeContent(w, r, "", fi.ModTime(), f)
}

const (
	androidApp = "app-litert2-release.apk"   // the release file people install on a phone, tablet or TV
	macNode    = "kinherd-node-darwin-arm64" // a release has the node for the Mac when it has this one
)

// latestRelease names the release this hub hands out now, the stable link to its Android app and the version of its node
// for the Mac; "" for what it does not have. The pages show a download only when there is one.
func (s *Server) latestRelease() (release, appURL, macVersion string) {
	if s.rels == nil {
		return "", "", ""
	}
	rel, err := s.rels.Latest(defaultChannel)
	if err != nil {
		return "", "", ""
	}
	if _, ok := rel.Artifact(androidApp); ok {
		appURL = "/downloads/" + latestAlias + "/" + androidApp
	}
	if _, ok := rel.Artifact(macNode); ok {
		macVersion = rel.Version
	}
	return rel.Release, appURL, macVersion
}

// latestAlias is the release name that /downloads/latest/<file> resolves to the channel's latest release.
const latestAlias = "latest"

// latestDownload redirects /downloads/latest/<file>[?channel=] to /downloads/<release>/<file> of the channel's
// latest release, when that release lists the file. The target is immutable and verified like any download; the
// redirect itself is never stored (an edge in front may keep even a short-lived one for hours), so a promoted or
// rolled-back release shows up at once.
func (s *Server) latestDownload(w http.ResponseWriter, r *http.Request, st *releases.Store, name string) {
	ch, ok := channelParam(r)
	if !ok {
		apierr.Write(w, apierr.BadRequest, "channel: [a-z][a-z0-9-]{0,31}")
		return
	}
	rel, err := st.Latest(ch)
	if err != nil {
		apierr.Write(w, apierr.NotFound, "no release on channel "+ch+" on this hub yet")
		return
	}
	if _, ok := rel.Artifact(name); !ok && name != releases.ManifestName {
		apierr.Write(w, apierr.NotFound, "release "+rel.Release+" has no "+name)
		return
	}
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Location", "/downloads/"+url.PathEscape(rel.Release)+"/"+url.PathEscape(name))
	w.WriteHeader(http.StatusFound)
}

func channelParam(r *http.Request) (string, bool) {
	c := r.URL.Query().Get("channel")
	if c == "" {
		return defaultChannel, true
	}
	return c, channelRe.MatchString(c)
}

var channelRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

// updates serves GET /updates/manifest.json: the signed manifest exactly as the publisher signed it.
func (s *Server) updates(w http.ResponseWriter, r *http.Request) {
	if !getOnly(w, r) {
		return
	}
	st := s.relStore(w)
	if st == nil || !s.publicLimit(w, r, "upd", s.cfg.Releases.ManifestPer10Min) {
		return
	}
	if r.URL.Path != "/updates/manifest.json" {
		apierr.Write(w, apierr.NotFound, "not found")
		return
	}
	ch, ok := channelParam(r)
	if !ok {
		apierr.Write(w, apierr.BadRequest, "channel: [a-z][a-z0-9-]{0,31}")
		return
	}
	rel, err := st.Latest(ch)
	if err != nil {
		apierr.Write(w, apierr.NotFound, "no release on channel "+ch+" on this hub yet")
		return
	}
	sum := sha256.Sum256(rel.Raw())
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("ETag", `"`+hex.EncodeToString(sum[:])+`"`)
	h.Set("Cache-Control", "public, max-age=300")
	http.ServeContent(w, r, "", rel.UploadedAt, bytes.NewReader(rel.Raw()))
}

// installScript serves GET /install.sh: the latest release's install.sh with this hub filled in as the default
// hub and download location (and, from the LAN listener, the LAN certificate pin), so
// `curl -fsSL <hub>/install.sh | sh` installs and pairs with the hub it came from.
func (s *Server) installScript(lan bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !getOnly(w, r) {
			return
		}
		st := s.relStore(w)
		if st == nil || !s.publicLimit(w, r, "dl", s.cfg.Releases.DownloadsPer10Min) {
			return
		}
		ch, ok := channelParam(r)
		if !ok {
			apierr.Write(w, apierr.BadRequest, "channel: [a-z][a-z0-9-]{0,31}")
			return
		}
		rel, err := st.Latest(ch)
		if err != nil {
			apierr.Write(w, apierr.NotFound, "no release on channel "+ch+" on this hub yet (an admin pushes one: kinherd release push)")
			return
		}
		// install.sh is the one file the hub executes logic on (it templates it), and people pipe it into sh: it must be
		// exactly the signed release's, checked now, not only at upload
		script, _, err := st.ReadVerified(rel.Release, "install.sh", 1<<20)
		if errors.Is(err, releases.ErrNotFound) {
			apierr.Write(w, apierr.NotFound, "release "+rel.Release+" has no install.sh")
			return
		}
		if err != nil {
			slog.Error("install.sh not served: it does not match the signed release", "release", rel.Release, "err", err)
			apierr.Write(w, apierr.Internal, "install.sh of "+rel.Release+" does not match its signed manifest; not served")
			return
		}
		pk := s.keys.PublicKeys() // one snapshot of the trusted set for the whole script
		ids := make([]string, 0, len(pk))
		for id := range pk {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		d := releases.InstallerDefaults{Release: rel.Release, Publishers: ids, PublisherKeys: pk}
		if lan {
			d.Hub, d.CertSHA256 = s.lanBase(r)
		} else {
			d.Hub, d.CertSHA256 = s.hubBase(r), s.hubCertSHA256()
		}
		if d.Hub != "" {
			d.ReleaseURL = d.Hub + releases.URL(rel.Release, "")
			d.ReleaseURL = strings.TrimSuffix(d.ReleaseURL, "/")
		}
		out, err := releases.TemplateInstaller(script, d)
		if err != nil {
			slog.Warn("install.sh not templated", "release", rel.Release, "err", err)
			apierr.Write(w, apierr.Internal, "install.sh cannot be served: "+err.Error())
			return
		}
		h := w.Header()
		h.Set("Content-Type", "text/plain; charset=utf-8")
		h.Set("Cache-Control", "no-cache")
		h.Set("X-AIGW-Release", rel.Release)
		_, _ = w.Write(out)
	}
}

// lanBase is the LAN endpoint the request came in on (or the first advertised one) as https://host:port, and its
// certificate pin.
func (s *Server) lanBase(r *http.Request) (string, string) {
	eps := s.LANEndpoints()
	for _, e := range eps {
		if u, err := url.Parse(e.URL); err == nil && strings.EqualFold(u.Host, r.Host) {
			return "https://" + u.Host, e.CertSha256
		}
	}
	if len(eps) > 0 {
		if u, err := url.Parse(eps[0].URL); err == nil && u.Host != "" {
			return "https://" + u.Host, eps[0].CertSha256
		}
	}
	return "", ""
}

func writeReleaseErr(w http.ResponseWriter, err error) {
	var mbe *http.MaxBytesError
	switch {
	case errors.Is(err, releases.ErrExists):
		apierr.Write(w, apierr.Conflict, err.Error())
	case errors.Is(err, releases.ErrInvalid):
		if strings.Contains(err.Error(), "signature") {
			apierr.Write(w, apierr.Forbidden, err.Error())
			return
		}
		apierr.Write(w, apierr.BadRequest, err.Error())
	case errors.As(err, &mbe):
		apierr.Write(w, apierr.PayloadTooLarge, "upload too large")
	default:
		slog.Warn("release upload failed", "err", err)
		apierr.Write(w, apierr.BadRequest, "upload failed: "+err.Error())
	}
}

func (s *Server) ingestRelease(r *http.Request, name string) (*releases.Release, error) {
	u, err := s.rels.Begin()
	if err != nil {
		return nil, err
	}
	q := r.URL.Query()
	replace, latest := q.Get("replace") == "1", q.Get("latest") == "1"
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if ct == "multipart/form-data" {
		mr, err := r.MultipartReader()
		if err != nil {
			u.Abort()
			return nil, fmt.Errorf("%w: multipart: %v", releases.ErrInvalid, err)
		}
		for {
			part, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				u.Abort()
				return nil, fmt.Errorf("%w: multipart: %v", releases.ErrInvalid, err)
			}
			fn := part.FileName()
			if fn == "" {
				continue
			}
			base := path.Base(strings.ReplaceAll(fn, `\`, "/"))
			if l := strings.ToLower(base); strings.HasSuffix(l, ".tar") || strings.HasSuffix(l, ".tar.gz") || strings.HasSuffix(l, ".tgz") {
				err = u.AddArchive(part)
			} else {
				err = u.Add(base, part)
			}
			if err != nil {
				u.Abort()
				return nil, err
			}
		}
	} else if err := u.AddArchive(r.Body); err != nil {
		u.Abort()
		return nil, err
	}
	return u.CommitNamed(name, replace, latest)
}

func (s *Server) adminReleases(w http.ResponseWriter, r *http.Request, rest string) {
	st := s.relStore(w)
	if st == nil {
		return
	}
	rest = strings.Trim(rest, "/")
	if rest == "" {
		if r.Method != http.MethodGet {
			notAllowed(w, "GET", false)
			return
		}
		list, err := st.List()
		if err != nil {
			apierr.Write(w, apierr.Internal, "listing releases failed")
			return
		}
		writeJSON(w, 200, map[string]any{"releases": list, "channels": st.Channels()})
		return
	}
	name, action, _ := strings.Cut(rest, "/")
	if !releases.ReleaseRe.MatchString(name) {
		apierr.Write(w, apierr.NotFound, "unknown endpoint "+trunc(r.URL.Path, 80))
		return
	}
	if name == latestAlias && action == "" && (r.Method == http.MethodPost || r.Method == http.MethodPut) {
		apierr.Write(w, apierr.BadRequest, `"latest" is reserved: /downloads/latest/<file> redirects to the channel's latest release`)
		return
	}
	switch {
	case action == "" && r.Method == http.MethodGet:
		rel, err := st.Get(name)
		if err != nil {
			apierr.Write(w, apierr.NotFound, "no release "+name)
			return
		}
		writeJSON(w, 200, map[string]any{"release": rel})
	case action == "" && (r.Method == http.MethodPost || r.Method == http.MethodPut):
		longTransfer(w, 2*time.Hour)
		r.Body = http.MaxBytesReader(w, r.Body, int64(s.cfg.Releases.MaxTotalMB)<<20+64<<20)
		rel, err := s.ingestRelease(r, name)
		if err != nil {
			writeReleaseErr(w, err)
			return
		}
		info(r).bytesIn = rel.Size
		slog.Info("release stored", "release", rel.Release, "version", rel.Version, "channel", rel.Channel, "files", len(rel.Artifacts),
			"bytes", rel.Size, "keyId", rel.KeyID, "latest", st.Channels()[rel.Channel])
		writeJSON(w, 201, map[string]any{"release": rel, "channels": st.Channels()})
	case action == "" && r.Method == http.MethodDelete:
		if err := st.Delete(name); err != nil {
			apierr.Write(w, apierr.NotFound, "no release "+name)
			return
		}
		slog.Info("release deleted", "release", name)
		writeJSON(w, 200, map[string]any{"ok": true, "channels": st.Channels()})
	case action == "latest" && r.Method == http.MethodPost:
		rel, err := st.Get(name)
		if err == nil {
			err = st.SetLatest(rel.Channel, name)
		}
		if err != nil {
			apierr.Write(w, apierr.NotFound, "no release "+name)
			return
		}
		slog.Info("release channel pointer moved", "channel", rel.Channel, "release", name)
		writeJSON(w, 200, map[string]any{"channels": st.Channels()})
	case action == "":
		notAllowed(w, "GET, POST, DELETE", false)
	default:
		apierr.Write(w, apierr.NotFound, "unknown endpoint "+trunc(r.URL.Path, 80))
	}
}
