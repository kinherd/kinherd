// SPDX-License-Identifier: Apache-2.0

package server

import (
	"testing"
)

func TestDownloadsLatestRedirect(t *testing.T) {
	e, priv := releaseEnv(t, nil)
	if r := e.do("GET", "/downloads/latest/app-litert2-release.apk", "", nil); r.status != 404 {
		t.Fatalf("latest before any release: %d %s", r.status, r.body)
	}
	for _, v := range []string{"0.1.0", "0.2.0"} {
		if r := e.do("POST", "/v1/admin/releases/node-v"+v, adminKey, releaseTar(t, priv, "node-v"+v, v, false)); r.status != 201 {
			t.Fatalf("upload %s: %d %s", v, r.status, r.body)
		}
	}
	r := e.do("GET", "/downloads/latest/app-litert2-release.apk", "", nil)
	if r.status != 302 || r.header.Get("Location") != "/downloads/node-v0.2.0/app-litert2-release.apk" ||
		r.header.Get("Cache-Control") != "public, max-age=60" {
		t.Fatalf("latest apk: %d %v", r.status, r.header)
	}
	if r := e.do("HEAD", "/downloads/latest/SHA256SUMS", "", nil); r.status != 302 || r.header.Get("Location") != "/downloads/node-v0.2.0/SHA256SUMS" {
		t.Fatalf("latest sums (HEAD): %d %v", r.status, r.header)
	}
	if r := e.do("GET", "/downloads/latest/release.json", "", nil); r.status != 302 {
		t.Fatalf("latest manifest: %d", r.status)
	}
	// the target serves the file
	if r := e.do("GET", "/downloads/node-v0.2.0/app-litert2-release.apk", "", nil); r.status != 200 || string(r.body) != "PK apk 0.2.0" {
		t.Fatalf("target: %d %q", r.status, r.body)
	}
	// rolling the channel back moves the alias
	if r := e.do("POST", "/v1/admin/releases/node-v0.1.0/latest", adminKey, nil); r.status != 200 {
		t.Fatalf("rollback: %d %s", r.status, r.body)
	}
	if r := e.do("GET", "/downloads/latest/app-litert2-release.apk", "", nil); r.header.Get("Location") != "/downloads/node-v0.1.0/app-litert2-release.apk" {
		t.Fatalf("after rollback: %v", r.header)
	}
	for _, p := range []string{"/downloads/latest/nope.apk", "/downloads/latest/", "/downloads/latest", "/downloads/latest/a/b"} {
		if r := e.do("GET", p, "", nil); r.status != 404 {
			t.Fatalf("%s: %d", p, r.status)
		}
	}
	if r := e.do("GET", "/downloads/latest/app-litert2-release.apk?channel=beta", "", nil); r.status != 404 {
		t.Fatalf("beta: %d", r.status)
	}
	if r := e.do("GET", "/downloads/latest/app-litert2-release.apk?channel=BAD!", "", nil); r.status != 400 {
		t.Fatalf("bad channel: %d", r.status)
	}
	if r := e.do("POST", "/downloads/latest/app-litert2-release.apk", "", nil); r.status != 405 {
		t.Fatalf("POST: %d", r.status)
	}
	// "latest" cannot be uploaded as a release name
	if r := e.do("POST", "/v1/admin/releases/latest", adminKey, releaseTar(t, priv, "latest", "0.3.0", false)); r.status != 400 {
		t.Fatalf("upload named latest: %d %s", r.status, r.body)
	}
}
