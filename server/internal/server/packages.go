// SPDX-License-Identifier: Apache-2.0

package server

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/packages"
)

// packageJSON is one package in GET /v1/packages, with download URLs.
type packageJSON struct {
	*packages.Package
	URLs map[string]string `json:"urls"`
	// Revoked: signed by a publisher key that was removed; kept, but not served to nodes (revoked.go).
	Revoked bool `json:"revoked,omitempty"`
	// RevokedBy: the serial of the signed revocation list that names it (revocations.go); never listed to nodes.
	RevokedBy int64 `json:"revokedBy,omitempty"`
}

func (s *Server) pkgJSON(p *packages.Package) packageJSON {
	u := map[string]string{}
	for _, f := range p.Files {
		u[f.Name] = "/v1/packages/" + p.ID + "/" + url.PathEscape(p.Version) + "/" + f.Name
	}
	j := packageJSON{Package: p, URLs: u, Revoked: !s.packageTrusted(p)}
	j.RevokedBy = s.packageRevokedBy(p)
	return j
}

// longTransfer lifts the HTTP server's read/write deadlines for one large upload or download.
func longTransfer(w http.ResponseWriter, d time.Duration) {
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(d))
	_ = rc.SetWriteDeadline(time.Now().Add(d))
}

func (s *Server) pkgStore(w http.ResponseWriter) *packages.Store {
	if s.pkgs == nil {
		apierr.Write(w, apierr.Unavailable, "the package store is not available (see the hub log)")
	}
	return s.pkgs
}

func (s *Server) listPackages(w http.ResponseWriter, st *packages.Store, kind string) {
	list, err := st.List()
	if err != nil {
		apierr.Write(w, apierr.Internal, "listing packages failed")
		return
	}
	out := make([]packageJSON, 0, len(list))
	for _, p := range list {
		if kind == "node" && s.packageRevoked(p) { // revocations.go: not listed to nodes
			continue
		}
		out = append(out, s.pkgJSON(p))
	}
	writeJSON(w, 200, map[string]any{"packages": out})
}

// packagesAPI serves GET /v1/packages, GET /v1/packages/{id}/{version} and GET|HEAD /v1/packages/{id}/{version}/{file}.
// Listing is for node and admin keys; files are for node keys only (checked by the dispatcher and here).
func (s *Server) packagesAPI(w http.ResponseWriter, r *http.Request, kind string) {
	st := s.pkgStore(w)
	if st == nil {
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		notAllowed(w, "GET, HEAD", false)
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/packages"), "/")
	if rest == "" {
		s.listPackages(w, st, kind)
		return
	}
	parts := strings.Split(rest, "/")
	if len(parts) < 2 || len(parts) > 3 {
		apierr.Write(w, apierr.NotFound, "unknown endpoint "+trunc(r.URL.Path, 80))
		return
	}
	id, version := parts[0], parts[1]
	if len(parts) == 2 {
		p, err := st.Get(id, version)
		if err != nil || (kind == "node" && s.packageRevoked(p)) {
			apierr.Write(w, apierr.NotFound, "no package "+id+" "+version)
			return
		}
		writeJSON(w, 200, map[string]any{"package": s.pkgJSON(p)})
		return
	}
	if kind != "node" {
		apierr.Write(w, apierr.Forbidden, "package files are served to node keys only")
		return
	}
	p, err := st.Get(id, version)
	if err != nil {
		apierr.Write(w, apierr.NotFound, "no package "+id+" "+version)
		return
	}
	if _, kid, err := packages.Verify(s.keys, p.Manifest); err != nil { // the signer of the verified manifest, trusted now
		apierr.Write(w, apierr.Forbidden, "package "+id+" "+version+" is not signed by a publisher key this hub trusts ("+kid+")")
		return
	}
	if n := s.packageRevokedBy(p); n > 0 { // revocations.go
		apierr.Write(w, apierr.Forbidden, fmt.Sprintf("package %s %s is revoked by revocation list %d", id, version, n))
		return
	}
	fh, f, err := st.Open(id, version, parts[2])
	if err != nil {
		apierr.Write(w, apierr.NotFound, "no file "+trunc(parts[2], 64)+" in package "+id+" "+version)
		return
	}
	defer fh.Close()
	info(r).model = id
	fi, err := fh.Stat()
	if err != nil {
		apierr.Write(w, apierr.Internal, "stat failed")
		return
	}
	longTransfer(w, 2*time.Hour)
	h := w.Header()
	h.Set("ETag", `"`+f.SHA256+`"`)
	h.Set("X-Content-SHA256", f.SHA256)
	h.Set("Cache-Control", "private, max-age=31536000, immutable")
	ct := "application/octet-stream"
	switch filepath.Ext(f.Name) {
	case ".json":
		ct = "application/json"
	case ".txt":
		ct = "text/plain; charset=utf-8"
	}
	h.Set("Content-Type", ct)
	// ServeContent answers Range / If-Range / If-None-Match against the ETag set above.
	http.ServeContent(w, r, f.Name, fi.ModTime(), fh)
}

// storePackageStatus maps package store errors to HTTP answers.
func writePackageErr(w http.ResponseWriter, err error) {
	var mbe *http.MaxBytesError
	switch {
	case errors.Is(err, packages.ErrExists):
		apierr.Write(w, apierr.Conflict, err.Error())
	case errors.Is(err, packages.ErrInvalid):
		if strings.Contains(err.Error(), "signature") {
			apierr.Write(w, apierr.Forbidden, err.Error())
			return
		}
		apierr.Write(w, apierr.BadRequest, err.Error())
	case errors.As(err, &mbe):
		apierr.Write(w, apierr.PayloadTooLarge, "upload too large")
	default:
		slog.Warn("package upload failed", "err", err)
		apierr.Write(w, apierr.BadRequest, "upload failed: "+err.Error())
	}
}

// ingestPackage reads an upload body: multipart/form-data (file parts named by their file names; a part whose
// file name ends in .tar, .tar.gz, .tgz or .zip is unpacked), or a raw tar / tar.gz / zip body.
func (s *Server) ingestPackage(r *http.Request, mr *multipart.Reader, replace bool) (*packages.Package, error) {
	defer s.invalidateMarketCache() // shareable reads the store's manifests
	u, err := s.pkgs.Begin()
	if err != nil {
		return nil, err
	}
	limit := int64(s.cfg.Packages.MaxUploadMB) << 20
	if mr == nil {
		ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if ct == "multipart/form-data" {
			if mr, err = r.MultipartReader(); err != nil {
				u.Abort()
				return nil, fmt.Errorf("%w: multipart: %v", packages.ErrInvalid, err)
			}
		}
	}
	if mr == nil {
		if err := u.AddArchive(io.LimitReader(r.Body, 4*limit)); err != nil {
			u.Abort()
			return nil, err
		}
		return u.Commit(replace)
	}
	n := 0
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			u.Abort()
			return nil, fmt.Errorf("%w: multipart: %v", packages.ErrInvalid, err)
		}
		fn := part.FileName()
		if fn == "" { // a plain form field
			if part.FormName() == "replace" {
				v, _ := io.ReadAll(io.LimitReader(part, 16))
				replace = replace || string(v) == "1" || string(v) == "on" || string(v) == "true"
			}
			continue
		}
		base := filepath.Base(filepath.ToSlash(fn))
		lower := strings.ToLower(base)
		if strings.HasSuffix(lower, ".tar") || strings.HasSuffix(lower, ".tar.gz") || strings.HasSuffix(lower, ".tgz") || strings.HasSuffix(lower, ".zip") {
			err = u.AddArchive(part)
		} else {
			err = u.Add(base, part)
		}
		if err != nil {
			u.Abort()
			return nil, err
		}
		n++
	}
	if n == 0 {
		u.Abort()
		return nil, fmt.Errorf("%w: no files in the upload", packages.ErrInvalid)
	}
	return u.Commit(replace)
}

// adminPackages serves /v1/admin/packages[/{id}/{version}]:
//
//	GET    /v1/admin/packages                      list
//	POST   /v1/admin/packages[?replace=1]          tar / tar.gz / zip body, or multipart files → 201 {"package":…}
//	DELETE /v1/admin/packages/{id}/{version}
func (s *Server) adminPackages(w http.ResponseWriter, r *http.Request, rest string) {
	st := s.pkgStore(w)
	if st == nil {
		return
	}
	switch {
	case rest == "" && r.Method == http.MethodGet:
		s.listPackages(w, st, "admin")
	case rest == "" && r.Method == http.MethodPost:
		longTransfer(w, 2*time.Hour)
		p, err := s.ingestPackage(r, nil, r.URL.Query().Get("replace") == "1")
		if err != nil {
			writePackageErr(w, err)
			return
		}
		info(r).bytesIn = p.Size
		slog.Info("package stored", "id", p.ID, "version", p.Version, "bytes", p.Size, "keyId", p.KeyID)
		writeJSON(w, 201, map[string]any{"package": s.pkgJSON(p)})
	case rest == "":
		notAllowed(w, "GET, POST", false)
	default:
		id, version, ok := strings.Cut(strings.Trim(rest, "/"), "/")
		if !ok || strings.Contains(version, "/") {
			apierr.Write(w, apierr.NotFound, "unknown endpoint "+trunc(r.URL.Path, 80))
			return
		}
		switch r.Method {
		case http.MethodGet:
			p, err := st.Get(id, version)
			if err != nil {
				apierr.Write(w, apierr.NotFound, "no package "+id+" "+version)
				return
			}
			writeJSON(w, 200, map[string]any{"package": s.pkgJSON(p)})
		case http.MethodDelete:
			if err := st.Delete(id, version); err != nil {
				apierr.Write(w, apierr.NotFound, "no package "+id+" "+version)
				return
			}
			s.invalidateMarketCache()
			slog.Info("package deleted", "id", id, "version", version)
			writeJSON(w, 200, map[string]any{"ok": true})
		default:
			notAllowed(w, "GET, DELETE", false)
		}
	}
}
