// SPDX-License-Identifier: Apache-2.0

package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"kinherd.dev/hub/node-linux/internal/hub"
)

// slowHub answers a file at chunk bytes per pause; after cutAt bytes of an answer the connection breaks (0: never),
// or says nothing more (silent). It runs on the test's clock.
type slowHub struct {
	file   []byte
	chunk  int
	pause  time.Duration
	cutAt  int
	silent bool
	etag   string
	plain  bool     // no Range
	gone   bool     // 404 after the first request
	down   int      // this many requests after the first fail
	asked  []string // the Range of every request
}

func (h *slowHub) RoundTrip(r *http.Request) (*http.Response, error) {
	h.asked = append(h.asked, r.Header.Get("Range"))
	if len(h.asked) > 1 && h.down > 0 {
		h.down--
		return nil, errors.New("connection refused")
	}
	if len(h.asked) > 1 && h.gone {
		return &http.Response{StatusCode: 404, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
	}
	res := &http.Response{StatusCode: 200, Header: http.Header{"Etag": {h.etag}}, Request: r}
	from := 0
	if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-", &from); err == nil && !h.plain && r.Header.Get("If-Range") == h.etag {
		res.StatusCode = 206
		res.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, len(h.file)-1, len(h.file)))
	} else {
		from = 0
	}
	res.ContentLength = int64(len(h.file) - from)
	res.Body = &slowBody{h: h, ctx: r.Context(), rest: h.file[from:]}
	return res, nil
}

type slowBody struct {
	h    *slowHub
	ctx  context.Context
	rest []byte
	sent int
}

func (b *slowBody) Close() error { return nil }

func (b *slowBody) Read(p []byte) (int, error) {
	if len(b.rest) == 0 {
		return 0, io.EOF
	}
	pause := b.h.pause
	if b.h.cutAt > 0 && b.sent >= b.h.cutAt {
		if !b.h.silent {
			return 0, io.ErrUnexpectedEOF
		}
		pause = 24 * time.Hour
	}
	select {
	case <-b.ctx.Done():
		return 0, b.ctx.Err()
	case <-time.After(pause):
	}
	n := copy(p[:min(len(p), b.h.chunk)], b.rest)
	b.rest, b.sent = b.rest[n:], b.sent+n
	return n, nil
}

func (h *slowHub) get() (b []byte, d *downloads, err error) {
	d = &downloads{wait: func(f func()) { f() }, transport: func(string) http.RoundTripper { return h },
		endpoints: func() []hub.Endpoint { return []hub.Endpoint{{URL: "wss://hub.example.org/v1/nodes/connect"}} }}
	res, err := d.client().Get("https://hub.example.org/v1/packages/m/1/m.tflite")
	if err != nil {
		return nil, d, err
	}
	defer res.Body.Close()
	b, err = io.ReadAll(res.Body)
	return b, d, err
}

func testFile(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i * 7)
	}
	return b
}

// A download may take as long as it needs while bytes come, and one cut in hours is no failure.
func TestSlowDownload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &slowHub{file: testFile(600), chunk: 1, pause: 20 * time.Second, cutAt: 400, etag: `"x"`}
		start := time.Now()
		b, _, err := h.get()
		if err != nil || !bytes.Equal(b, h.file) {
			t.Fatalf("%d bytes, %v", len(b), err)
		}
		if took := time.Since(start); took < 3*time.Hour || len(h.asked) != 2 {
			t.Errorf("took %s, asked %q", took, h.asked)
		}
	})
}

// A download that is cut, or goes silent, goes on where it stopped.
func TestDownloadResumes(t *testing.T) {
	for _, silent := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			h := &slowHub{file: testFile(1000), chunk: 100, pause: time.Second, cutAt: 400, silent: silent, etag: `"x"`, down: 3}
			b, _, err := h.get()
			if err != nil || !bytes.Equal(b, h.file) {
				t.Fatalf("silent %v: %d bytes, %v", silent, len(b), err)
			}
			if want := []string{"", "bytes=400-", "bytes=400-", "bytes=400-", "bytes=400-"}; len(h.asked) != 6 || !slices.Equal(h.asked[:5], want) {
				t.Errorf("silent %v: asked %q", silent, h.asked)
			}
		})
	}
}

// No byte for stallLimit ends a download; it is worth another try later. A hub that cannot send the rest does not
// get the file mixed up.
func TestDownloadFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &slowHub{file: testFile(1000), chunk: 100, pause: time.Second, cutAt: 400, etag: `"x"`, down: 1 << 30}
		start := time.Now()
		b, d, err := h.get()
		if err == nil || !d.again || len(b) != 400 || !strings.Contains(err.Error(), "no data for 2m0s (400 bytes so far)") {
			t.Fatalf("%d bytes, again %v, %v", len(b), d.again, err)
		}
		if took := time.Since(start).Round(time.Second); took != stallLimit+4*time.Second {
			t.Errorf("gave up after %s", took)
		}
	})
	for _, h := range []*slowHub{{etag: `"x"`, plain: true}, {etag: `"x"`, gone: true}, {}} {
		synctest.Test(t, func(t *testing.T) {
			h.file, h.chunk, h.pause, h.cutAt = testFile(1000), 100, time.Second, 400
			if b, d, err := h.get(); err == nil || !d.again || len(b) != 400 {
				t.Errorf("%d bytes, again %v, %v", len(b), d.again, err)
			}
		})
	}
}

// The hub's LAN address comes first; one that does not have the file leaves it to the public one.
func TestDownloadEndpoints(t *testing.T) {
	for _, lan := range []int{0, 404, 503} {
		var asked []string
		d := &downloads{wait: func(f func()) { f() }, endpoints: func() []hub.Endpoint {
			return []hub.Endpoint{{URL: "wss://192.168.1.2:8095/v1/nodes/connect", CertSHA256: "ab"}, {URL: "wss://hub.example.org/v1/nodes/connect"}}
		}, transport: func(pin string) http.RoundTripper {
			return roundTrip(func(r *http.Request) (*http.Response, error) {
				asked = append(asked, pin+" "+r.URL.String())
				code := 200
				if pin != "" {
					if code = lan; code == 0 {
						return nil, errors.New("connection refused")
					}
				}
				return &http.Response{StatusCode: code, Header: http.Header{}, ContentLength: 2, Body: io.NopCloser(strings.NewReader("ok"))}, nil
			})
		}}
		res, err := d.client().Get("https://hub.example.org/v1/packages/m/1/m.tflite")
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(res.Body)
		if string(b) != "ok" || err != nil || d.again {
			t.Errorf("LAN %d: %q, %v", lan, b, err)
		}
		if want := []string{"ab https://192.168.1.2:8095/v1/packages/m/1/m.tflite", " https://hub.example.org/v1/packages/m/1/m.tflite"}; !slices.Equal(asked, want) {
			t.Errorf("LAN %d: asked %q", lan, asked)
		}
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A publisher key removed while a recipe downloads takes effect at once, not after the download.
func TestTrustChangeDuringDownload(t *testing.T) {
	n, h := recipeNode(t)
	fakeModels(t)
	store := h.Config.Handler
	var gone bool
	h.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if path.Base(r.URL.Path) == "labels.txt" {
			removeA(t, n)
			for i := 0; i < 200 && !gone; i++ {
				n.mu.Lock()
				gone = n.slots["pkg-a"] == nil
				n.mu.Unlock()
				time.Sleep(5 * time.Millisecond)
			}
		}
		store.ServeHTTP(w, r)
	})
	n.slots["pkg-c"].pkg.Manifest.Version = "0.9"
	// another build of the same version is on the hub, so the recipe downloads it
	h.mu.Lock()
	h.files = testPackageModel(t, "pkg-c", "another build", seedKey(200))
	h.mu.Unlock()
	var p pushes
	p.push(n, signRecipe(t, seedKey(200), goodRecipe))
	if got := p.statuses(); !slices.Equal(got, []string{"r applied"}) {
		t.Errorf("sent %+v", p.sent)
	}
	if !gone {
		t.Error("pkg-a was still loaded at the end of the download")
	}
}
