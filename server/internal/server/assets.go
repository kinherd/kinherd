// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"io/fs"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
)

// webAsset is one file of web/static, or the stylesheet of the public pages, held compressed and named by its content: a
// page never runs with the stylesheet or the script of another version, whatever a browser or an edge in front has stored.
type webAsset struct {
	raw, gz   []byte
	ver, kind string
}

var webAssets = func() map[string]webAsset {
	files := map[string][]byte{}
	for pattern, from := range map[string]embed.FS{"web/static/*": webFS, "web/public/*.css": publicFS} {
		names, _ := fs.Glob(from, pattern)
		for _, n := range names {
			files[path.Base(n)], _ = from.ReadFile(n)
		}
	}
	return loadAssets(files)
}()

// jsImport is a script's import of another one. Its address gets that file's version, as the addresses in a page do.
var jsImport = regexp.MustCompile(`(?m)^(import .* from "\./)([^"]+)";$`)

func loadAssets(files map[string][]byte) map[string]webAsset {
	kinds := map[string]string{".css": "text/css; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".svg": "image/svg+xml"}
	out := map[string]webAsset{}
	var load func(name string) webAsset
	load = func(name string) webAsset {
		if a, ok := out[name]; ok {
			return a
		}
		b := files[name]
		if path.Ext(name) == ".js" {
			b = jsImport.ReplaceAllFunc(b, func(line []byte) []byte {
				m := jsImport.FindSubmatch(line)
				return fmt.Appendf(nil, `%s%s?v=%s";`, m[1], m[2], load(string(m[2])).ver)
			})
		}
		var z bytes.Buffer
		zw, _ := gzip.NewWriterLevel(&z, gzip.BestCompression)
		_, _ = zw.Write(b)
		_ = zw.Close()
		sum := sha256.Sum256(b)
		out[name] = webAsset{raw: b, gz: z.Bytes(), ver: hex.EncodeToString(sum[:6]), kind: kinds[path.Ext(name)]}
		return out[name]
	}
	for name := range files {
		load(name)
	}
	return out
}

// assetURL is the address of a static file below prefix; it changes with the file's content.
func assetURL(prefix, name string) string { return prefix + name + "?v=" + webAssets[name].ver }

// serveAsset answers a static file: for good under its own version, else (an old page, a plain address) checked on
// every use.
func serveAsset(w http.ResponseWriter, r *http.Request, name string) {
	a, ok := webAssets[name]
	if !ok {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	h := w.Header()
	h.Set("Cache-Control", "no-cache")
	if r.URL.Query().Get("v") == a.ver {
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	h.Set("Vary", "Accept-Encoding")
	b, tag, encoding := a.raw, a.ver, ""
	if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		b, tag, encoding = a.gz, a.ver+"-gz", "gzip"
	}
	h.Set("ETag", `"`+tag+`"`)
	if strings.Contains(r.Header.Get("If-None-Match"), `"`+tag+`"`) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if encoding != "" {
		h.Set("Content-Encoding", encoding)
	}
	h.Set("Content-Type", a.kind)
	h.Set("Content-Length", strconv.Itoa(len(b)))
	if r.Method == http.MethodGet {
		_, _ = w.Write(b)
	}
}
