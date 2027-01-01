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
