// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"kinherd.dev/hub/node-linux/internal/hub"
)

// A package download may take hours on a slow line: it has no limit as a whole, only on silence. A connection that
// brings nothing for quietLimit is replaced, and the file goes on where it stopped; a file that gets nothing for
// stallLimit fails.
const (
	quietLimit = 30 * time.Second
	stallLimit = 2 * time.Minute
)

// downloads is the HTTP transport of the package installer (pkg.Installer): it asks the hub at the address the link
// is on, and the body it returns resumes after a cut. The installer checks the whole file's SHA-256 as before.
type downloads struct {
	endpoints func() []hub.Endpoint              // the hub's addresses, in the order to try them
	transport func(pin string) http.RoundTripper // for an address with this certificate pin
	wait      func(func())                       // runs one wait for the network
	again     bool                               // the last request failed for a cause that passes: the network, a hub that is down or does not have the file yet
}

// newDownloads is the transport for one recipe. While it waits for the network it lets go of enforceMu, which its
// user holds: a publisher key or package revoked during a long download takes effect at once.
func (n *Node) newDownloads() *downloads {
	byPin := map[string]http.RoundTripper{}
	return &downloads{endpoints: n.hubEndpoints, transport: func(pin string) http.RoundTripper {
		if byPin[pin] == nil {
			byPin[pin] = hub.HTTPClient(pin, 0).Transport
		}
		return byPin[pin]
	}, wait: func(f func()) {
		n.enforceMu.Unlock()
		defer n.enforceMu.Lock()
		f()
	}}
}

func (d *downloads) client() *http.Client {
	c := hub.HTTPClient("", 0) // no redirects
	c.Transport = d
	return c
}

// hubEndpoints are the hub's addresses for a request with the node's token: the LAN endpoint the link is on, then
// the public URL.
func (n *Node) hubEndpoints() []hub.Endpoint {
	eps := []hub.Endpoint{{URL: n.Creds.WSURL, CertSHA256: n.Creds.Pin.CertSHA256}}
	if l := n.link.Load(); l != nil {
		if e, ok := l.Endpoint(); ok && e.URL != n.Creds.WSURL {
			eps = append([]hub.Endpoint{e}, eps...)
		}
	}
	return eps
}

func (d *downloads) RoundTrip(req *http.Request) (res *http.Response, err error) {
	d.again = false
	b := &download{d: d, req: req, last: time.Now()}
	d.wait(func() { res, err = b.open() })
	if err != nil {
		d.again = true
		return nil, err
	}
	d.again = passes(res.StatusCode) || res.StatusCode == http.StatusNotFound
	b.size, b.etag = res.ContentLength, res.Header.Get("ETag")
	res.Body = b
	return res, nil
}

// passes reports whether a hub's answer may be another one within the same download.
func passes(code int) bool { return code >= 500 || code == http.StatusTooManyRequests }

// download is the body of one file.
type download struct {
	d    *downloads
	req  *http.Request
	size int64 // -1: unknown
	etag string
	off  int64     // bytes read so far
	last time.Time // when the last ones came

	body   io.ReadCloser // nil after a cut
	cancel context.CancelFunc
}

func (b *download) Close() error {
	b.cut()
	return nil
}

func (b *download) cut() {
	if b.body != nil {
		b.body.Close()
		b.cancel()
		b.body = nil
	}
}

// open asks for the file from off on, at each address of the hub until one has it; the last one's answer counts.
func (b *download) open() (res *http.Response, err error) {
	for _, e := range b.d.endpoints() {
		b.cut()
		if res, err = b.ask(e); err == nil && (res.StatusCode == http.StatusOK || res.StatusCode == http.StatusPartialContent) {
			break
		}
	}
	return res, err
}

func (b *download) ask(e hub.Endpoint) (*http.Response, error) {
	base, err := url.Parse(httpBase(e.URL))
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(b.req.Context())
	req := b.req.Clone(ctx)
	req.URL.Scheme, req.URL.Host, req.Host = base.Scheme, base.Host, ""
	req.Header.Set("Accept-Encoding", "identity") // offsets count the file's own bytes
	if b.off > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", b.off))
		req.Header.Set("If-Range", b.etag)
	}
	quiet := time.AfterFunc(quietLimit, cancel)
	res, err := b.d.transport(e.CertSHA256).RoundTrip(req)
	quiet.Stop()
	if err != nil {
		cancel()
		return nil, err
	}
	b.body, b.cancel = res.Body, cancel
	return res, nil
}

func (b *download) Read(p []byte) (n int, err error) {
	b.d.wait(func() { n, err = b.read(p) })
	return n, err
}

func (b *download) read(p []byte) (int, error) {
	for pause := time.Second; ; pause = min(2*pause, 15*time.Second) {
		var err error
		if b.body == nil {
			var final bool
			if final, err = b.resume(); final {
				return 0, err
			}
		}
		if err == nil {
			quiet := time.AfterFunc(quietLimit, b.cancel)
			var n int
			n, err = b.body.Read(p)
			quiet.Stop()
			if n > 0 || len(p) == 0 {
				b.off, b.last = b.off+int64(n), time.Now()
				return n, nil
			}
			if err == io.EOF && (b.size < 0 || b.off >= b.size) {
				return 0, io.EOF
			}
			b.cut()
		}
		left := stallLimit - time.Since(b.last)
		if left <= 0 || b.req.Context().Err() != nil {
			b.d.again = true
			return 0, fmt.Errorf("no data for %s (%d bytes so far): %w", time.Since(b.last).Round(time.Second), b.off, err)
		}
		select {
		case <-b.req.Context().Done():
		case <-time.After(min(pause, left)):
		}
	}
}

// resume asks for the rest after a cut. final: asking again cannot help.
func (b *download) resume() (final bool, err error) {
	if b.etag == "" && b.off > 0 {
		b.d.again = true
		return true, errors.New("the connection broke and the hub does not say which file it was")
	}
	res, err := b.open()
	if err != nil {
		return false, err
	}
	switch {
	case res.StatusCode == http.StatusPartialContent && strings.HasPrefix(res.Header.Get("Content-Range"), fmt.Sprintf("bytes %d-", b.off)):
		return false, nil
	case res.StatusCode == http.StatusOK && b.off == 0:
		return false, nil
	case passes(res.StatusCode):
		b.cut()
		return false, fmt.Errorf("hub answered HTTP %d", res.StatusCode)
	}
	b.cut()
	// the whole file, not the rest, or no file any more: start over later
	b.d.again = res.StatusCode == http.StatusOK || res.StatusCode == http.StatusNotFound
	return true, fmt.Errorf("the connection broke and the hub answered HTTP %d for the rest", res.StatusCode)
}
