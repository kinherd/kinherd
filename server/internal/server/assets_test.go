// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The pages name their stylesheet, script and icon by content: those addresses are stored for good, every other one is
// checked on each use. Answers are compressed and say how long they are.
func TestAssetsAreNamedByContent(t *testing.T) {
	e := accountEnv(t, nil)
	link := regexp.MustCompile(`(?:href|src)="(/(?:admin|account)/static/([^"?]+)\?v=[0-9a-f]{12})"`)
	n := 0
	for _, page := range []string{"/admin/login", "/account/signin"} {
		for _, m := range link.FindAllStringSubmatch(string(e.do("GET", page, "", nil).body), -1) {
			n++
			want, _ := webFS.ReadFile("web/static/" + m[2])
			r := e.do("GET", m[1], "", nil, "Accept-Encoding", "gzip")
			zr, err := gzip.NewReader(bytes.NewReader(r.body))
			if err != nil {
				t.Fatalf("%s: %v", m[1], err)
			}
			if got, _ := io.ReadAll(zr); !bytes.Equal(got, want) || r.header.Get("Content-Length") != strconv.Itoa(len(r.body)) ||
				r.header.Get("Cache-Control") != "public, max-age=31536000, immutable" || r.header.Get("Content-Type") == "" {
				t.Errorf("%s: %d bytes, %v", m[1], len(got), r.header)
			}
			plain := e.do("GET", m[1], "", nil, "Accept-Encoding", "identity")
			if !bytes.Equal(plain.body, want) || plain.header.Get("Content-Encoding") != "" {
				t.Errorf("%s uncompressed: %v", m[1], plain.header)
			}
			if r := e.do("GET", m[1], "", nil, "Accept-Encoding", "gzip", "If-None-Match", "W/"+r.header.Get("ETag")); r.status != http.StatusNotModified || len(r.body) != 0 {
				t.Errorf("%s again: %d", m[1], r.status)
			}
		}
	}
	if n != 5 {
		t.Errorf("%d versioned files on the two pages", n)
	}
	for _, old := range []string{"/account/static/account.css", "/account/static/account.css?v=000000000000"} {
		if r := e.do("GET", old, "", nil); r.status != 200 || r.header.Get("Cache-Control") != "no-cache" {
			t.Errorf("%s: %d %v", old, r.status, r.header)
		}
	}
	m := regexp.MustCompile(`href="(/public/registry/registry\.css\?v=[0-9a-f]{12})"`).FindSubmatch(e.do("GET", "/public/registry", "", nil).body)
	if m == nil {
		t.Fatal("the public pages name their stylesheet without a version")
	}
	if r := e.do("GET", string(m[1]), "", nil); r.status != 200 || r.header.Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Errorf("%s: %d %v", m[1], r.status, r.header)
	}
	if r := e.do("GET", "/admin/static/", "", nil); r.status != http.StatusNotFound {
		t.Errorf("a list of the files: %d", r.status)
	}
	if r := e.do("HEAD", "/admin/static/style.css", "", nil, "Accept-Encoding", "identity"); r.status != 200 || r.header.Get("Content-Length") == "" {
		t.Errorf("HEAD: %d %v", r.status, r.header)
	}
	e.st.Flush()
	rows, _, _ := e.st.AuditPage(100, 0, "", "")
	for _, x := range rows {
		if strings.Contains(x.Endpoint, "/static/") {
			t.Errorf("audited: %s", x.Endpoint)
		}
	}
}

// A script names the one it imports with its version too, so an edge never pairs the new one with an old one.
func TestScriptsNameTheirImportsByContent(t *testing.T) {
	e := accountEnv(t, nil)
	try := e.do("GET", assetURL("/account/static/", "try.js"), "", nil, "Accept-Encoding", "identity")
	m := regexp.MustCompile(`from "\./(sealed\.js\?v=[0-9a-f]{12})";`).FindSubmatch(try.body)
	if m == nil || try.header.Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Fatalf("try.js: %v %.300s", try.header, try.body)
	}
	want, _ := webFS.ReadFile("web/static/sealed.js")
	if r := e.do("GET", "/account/static/"+string(m[1]), "", nil, "Accept-Encoding", "identity"); !bytes.Equal(r.body, want) ||
		r.header.Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Errorf("%s: %d %v", m[1], r.status, r.header)
	}

	files := map[string][]byte{"try.js": []byte("import { a } from \"./sealed.js\";\n"), "sealed.js": []byte("export const a = 1;\n")}
	old := loadAssets(files)
	files["sealed.js"] = []byte("export const a = 2;\n")
	if now := loadAssets(files); now["try.js"].ver == old["try.js"].ver || !strings.Contains(string(now["try.js"].raw), "./sealed.js?v="+now["sealed.js"].ver+`"`) {
		t.Errorf("another sealed.js: try.js %s, before %s: %s", now["try.js"].ver, old["try.js"].ver, now["try.js"].raw)
	}
	for name, a := range webAssets {
		if strings.HasSuffix(name, ".js") && regexp.MustCompile(`(?:from|import)\s*\(?\s*["']\.[^"'?]*["']`).Match(a.raw) {
			t.Errorf("%s imports a file without its version", name)
		}
	}
}
