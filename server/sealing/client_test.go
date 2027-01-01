// SPDX-License-Identifier: Apache-2.0

package sealing

import (
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeHub serves /v1/sealing/keys with one node's job key and answers sealed runs from that node: it opens the
// request with the job key and seals the reply (the body upper-cased). answer, when set, replaces the reply.
type fakeHub struct {
	t      *testing.T
	node   string
	job    *ecdh.PrivateKey
	bundle *JobKey
	runs   atomic.Int32
	answer func(w http.ResponseWriter, r *Request)
}

func newFakeHub(t *testing.T, node string, now time.Time) (*fakeHub, *httptest.Server) {
	job, _ := ecdh.X25519().GenerateKey(rand.Reader)
	_, dev, _ := ed25519.GenerateKey(rand.Reader)
	h := &fakeHub{t: t, node: node, job: job, bundle: SignEd25519(job.PublicKey(), dev, now.Add(-time.Hour), now.Add(24*time.Hour))}
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return h, ts
}

func (h *fakeHub) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Header.Get("Authorization") != "Bearer client-key" {
		http.Error(w, `{"error":{"code":"unauthorized"}}`, 401)
		return
	}
	switch {
	case req.Method == "GET" && req.URL.Path == "/v1/sealing/keys":
		json.NewEncoder(w).Encode(map[string]any{"keys": []KeyEntry{{Node: h.node, JobKey: *h.bundle, Fingerprint: h.bundle.Fingerprint(), Short: Short(h.bundle.Fingerprint())}}})
	case req.Method == "POST" && req.URL.Path == "/v1/models/m/run":
		h.runs.Add(1)
		env, _ := io.ReadAll(req.Body)
		r, err := OpenRequest(SingleKey{h.job}, Binding{Node: h.node, Model: "m"}, env)
		if err != nil {
			h.t.Errorf("hub cannot open the request: %v", err)
			http.Error(w, `{"error":{"code":"sealed_invalid"}}`, 400)
			return
		}
		if h.answer != nil {
			h.answer(w, r)
			return
		}
		out, _ := r.SealResponse("text/plain", []byte(strings.ToUpper(string(r.Body))))
		json.NewEncoder(w).Encode(map[string]any{"sealed": base64.StdEncoding.EncodeToString(out), "node": h.node})
	default:
		http.NotFound(w, req)
	}
}

func TestClientFailsClosedWithoutPin(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	h, ts := newFakeHub(t, "tv", now)
	c := &Client{Hub: ts.URL + "/", Key: "client-key", Now: func() time.Time { return now }}
	if _, err := c.Run(t.Context(), "m", "text/plain", []byte("hi")); !errors.Is(err, ErrNoTrustedKey) || !strings.Contains(err.Error(), "job_key_unpinned") {
		t.Fatalf("unpinned, no TOFU: %v", err)
	}
	if h.runs.Load() != 0 || len(c.Pinned()) != 0 {
		t.Fatal("sent a request, or pinned, without a trusted key")
	}
}

func TestClientTrustOnFirstUseThenPinHolds(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	h, ts := newFakeHub(t, "tv", now)
	c := &Client{Hub: ts.URL, Key: "client-key", TrustOnFirstUse: true, Now: func() time.Time { return now }}
	a, err := c.Run(t.Context(), "m", "text/plain", []byte("hi"))
	if err != nil || a.Status != 200 || string(a.Body) != "HI" || a.Meta["node"] != "tv" || a.Meta["sealed"] != nil {
		t.Fatalf("tofu run: %+v %v", a, err)
	}
	pins := c.Pinned()
	if pins["tv"] != h.bundle.Fingerprint() {
		t.Fatalf("TOFU did not pin the device: %v", pins)
	}
	pins["tv"] = "changed" // Pinned returns a copy
	if c.Pinned()["tv"] != h.bundle.Fingerprint() {
		t.Fatal("Pinned exposed the client's map")
	}
	// The node now shows another device's key: refused although TOFU is on, and nothing is sent.
	job, _ := ecdh.X25519().GenerateKey(rand.Reader)
	_, dev, _ := ed25519.GenerateKey(rand.Reader)
	h.bundle = SignEd25519(job.PublicKey(), dev, now.Add(-time.Hour), now.Add(time.Hour))
	if _, err := c.Run(t.Context(), "m", "text/plain", []byte("hi")); !errors.Is(err, ErrNoTrustedKey) || !strings.Contains(err.Error(), "job_key_mismatch") {
		t.Fatalf("swapped device key: %v", err)
	}
	if h.runs.Load() != 1 {
		t.Fatalf("runs = %d, want 1", h.runs.Load())
	}
}

func TestClientPins(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	h, ts := newFakeHub(t, "tv", now)
	short := Short(h.bundle.Fingerprint())
	for name, pins := range map[string]map[string]string{
		"by node":                    {"tv": short},
		"device moved to a new name": {"old-tv": short},
	} {
		c := &Client{Hub: ts.URL, Key: "client-key", Pins: pins, Now: func() time.Time { return now }}
		if a, err := c.Run(t.Context(), "m", "text/plain", []byte("x")); err != nil || string(a.Body) != "X" {
			t.Fatalf("%s: %+v %v", name, a, err)
		}
	}
	// A pin for this node that does not match fails closed even with TOFU allowed, and so does an expired key.
	c := &Client{Hub: ts.URL, Key: "client-key", Pins: map[string]string{"tv": "0000 0000 0000 0000 0000"}, TrustOnFirstUse: true, Now: func() time.Time { return now }}
	if _, err := c.Run(t.Context(), "m", "text/plain", nil); !errors.Is(err, ErrNoTrustedKey) {
		t.Fatalf("wrong pin: %v", err)
	}
	late := now.Add(25 * time.Hour)
	c = &Client{Hub: ts.URL, Key: "client-key", Pins: map[string]string{"tv": short}, Now: func() time.Time { return late }}
	if _, err := c.Run(t.Context(), "m", "text/plain", nil); !errors.Is(err, ErrNoTrustedKey) || !strings.Contains(err.Error(), "job_key_unknown") {
		t.Fatalf("expired key: %v", err)
	}
	if h.runs.Load() != 2 {
		t.Fatalf("runs = %d, want 2 (only the two trusted runs)", h.runs.Load())
	}
}

func TestClientAnswers(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	h, ts := newFakeHub(t, "tv", now)
	c := &Client{Hub: ts.URL, Key: "client-key", Pins: map[string]string{"tv": Short(h.bundle.Fingerprint())}, Now: func() time.Time { return now }}
	plain := func(status int, body string) func(http.ResponseWriter, *Request) {
		return func(w http.ResponseWriter, _ *Request) { w.WriteHeader(status); io.WriteString(w, body) }
	}
	cases := []struct {
		name    string
		answer  func(http.ResponseWriter, *Request)
		status  int  // a returned answer's status
		invalid bool // an ErrInvalid error instead
	}{
		{"listed plain error", plain(429, `{"error":{"code":"rate_limited"}}`), 429, false},
		{"unlisted plain error", plain(400, `{"error":{"code":"made_up"}}`), 0, true},
		{"2xx without sealed body", plain(200, `{"node":"tv"}`), 0, true},
		{"2xx with a listed error code but no sealed body", plain(200, `{"error":{"code":"rate_limited"}}`), 0, true},
		{"sealed not base64", plain(200, `{"sealed":"%%%"}`), 0, true},
		{"sealed for another request", func(w http.ResponseWriter, r *Request) {
			other := *r
			other.Enc = append([]byte(nil), r.Enc...)
			other.Enc[0] ^= 1
			out, _ := other.SealResponse("text/plain", []byte("x"))
			io.WriteString(w, `{"sealed":"`+base64.StdEncoding.EncodeToString(out)+`"}`)
		}, 0, false},
	}
	for _, tc := range cases {
		h.answer = tc.answer
		a, err := c.Run(t.Context(), "m", "text/plain", []byte("x"))
		switch {
		case tc.status != 0:
			if err != nil || a.Status != tc.status {
				t.Errorf("%s: %+v %v", tc.name, a, err)
			}
		case tc.invalid:
			if !errors.Is(err, ErrInvalid) {
				t.Errorf("%s: want ErrInvalid, got %+v %v", tc.name, a, err)
			}
		default:
			if err == nil {
				t.Errorf("%s: accepted", tc.name)
			}
		}
	}
	bad := &Client{Hub: ts.URL, Key: "wrong", TrustOnFirstUse: true}
	if _, err := bad.Keys(t.Context(), "m"); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("bad key: %v", err)
	}
}

func TestClientRefusesRedirects(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	_, hub := newFakeHub(t, "tv", now)
	var got atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.Add(1)
		hub.Config.Handler.ServeHTTP(w, r) // it would serve the run
	}))
	defer other.Close()
	for _, where := range []string{"/v1/sealing/keys", "/v1/models/m/run"} {
		for _, status := range []int{302, 307, 308} {
			first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == where {
					http.Redirect(w, r, other.URL+r.URL.RequestURI(), status)
					return
				}
				hub.Config.Handler.ServeHTTP(w, r)
			}))
			for _, h := range []*http.Client{nil, first.Client()} {
				c := &Client{Hub: first.URL, Key: "client-key", HTTP: h, TrustOnFirstUse: true, Now: func() time.Time { return now }}
				if _, err := c.Run(t.Context(), "m", "text/plain", []byte("x")); !errors.Is(err, ErrInvalid) {
					t.Errorf("%s %d: err = %v, want ErrInvalid", where, status, err)
				}
				if h != nil && h.CheckRedirect != nil {
					t.Error("the caller's client was changed")
				}
			}
			first.Close()
		}
	}
	if n := got.Load(); n != 0 {
		t.Errorf("the second address got %d requests", n)
	}
}

// device is one node of a deviceHub: it opens what is sealed to its job key and answers "ran on <name>", unless
// answer writes something else.
type device struct {
	name   string
	job    *ecdh.PrivateKey
	key    ed25519.PrivateKey
	bundle *JobKey
	answer func(w http.ResponseWriter, r *Request)
}

func newDevice(name string, now time.Time) *device {
	d := &device{name: name}
	_, d.key, _ = ed25519.GenerateKey(rand.Reader)
	d.rotate(now)
	return d
}

// rotate gives the device a new job key under the same device key, as a restart does.
func (d *device) rotate(now time.Time) {
	d.job, _ = ecdh.X25519().GenerateKey(rand.Reader)
	d.bundle = SignEd25519(d.job.PublicKey(), d.key, now.Add(-time.Hour), now.Add(24*time.Hour))
}

// deviceHub routes a sealed run to the device that holds its job key, like a hub with several nodes.
type deviceHub struct {
	t       *testing.T
	mu      sync.Mutex // one request at a time
	devices []*device
	keys    int                // GETs of the key list
	runs    []string           // the device of each run, "?" for an unknown key
	onKeys  func(keyCalls int) // after the list was made
	list    func() []*device   // instead of devices
}

func (h *deviceHub) ran() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return strings.Join(h.runs, " ")
}

func (h *deviceHub) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if req.Method == "GET" {
		h.keys++
		ds := h.devices
		if h.list != nil {
			ds = h.list()
		}
		out := []KeyEntry{}
		for _, d := range ds {
			out = append(out, KeyEntry{Node: d.name, JobKey: *d.bundle})
		}
		json.NewEncoder(w).Encode(map[string]any{"keys": out})
		if h.onKeys != nil {
			h.onKeys(h.keys)
		}
		return
	}
	env, _ := io.ReadAll(req.Body)
	hd, err := ParseHeader(env)
	if err != nil {
		h.t.Error(err)
	}
	for _, d := range h.devices {
		if d.bundle.KID != hd.KeyID() {
			continue
		}
		h.runs = append(h.runs, d.name)
		r, err := OpenRequest(SingleKey{d.job}, Binding{Node: d.name, Model: "m"}, env)
		if err != nil {
			h.t.Error(err)
			return
		}
		if d.answer != nil {
			d.answer(w, r)
			return
		}
		out, _ := r.SealResponse("text/plain", []byte("ran on "+d.name))
		json.NewEncoder(w).Encode(map[string]any{"sealed": base64.StdEncoding.EncodeToString(out)})
		return
	}
	h.runs = append(h.runs, "?")
	w.WriteHeader(409)
	io.WriteString(w, `{"error":{"code":"job_key_unknown"}}`)
}

func newDeviceHub(t *testing.T, now time.Time, names ...string) (*deviceHub, *Client) {
	h := &deviceHub{t: t}
	pins := map[string]string{}
	for _, n := range names {
		d := newDevice(n, now)
		h.devices, pins[n] = append(h.devices, d), d.bundle.Fingerprint()
	}
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return h, &Client{Hub: ts.URL, Key: "client-key", Pins: pins, Now: func() time.Time { return now }}
}

// plainly answers without a sealed body: what a node says before it opened the request, and the hub's own errors.
func plainly(status int, code string) func(http.ResponseWriter, *Request) {
	return func(w http.ResponseWriter, _ *Request) {
		w.WriteHeader(status)
		io.WriteString(w, `{"error":{"code":"`+code+`"}}`)
	}
}

func sealedError(status int, code string) func(http.ResponseWriter, *Request) {
	return func(w http.ResponseWriter, r *Request) {
		out, _ := r.SealResponse("application/json", []byte(`{"error":{"code":"`+code+`","message":"why"}}`))
		w.WriteHeader(status)
		io.WriteString(w, `{"error":{"code":"`+code+`","message":"sealed"},"sealed":"`+base64.StdEncoding.EncodeToString(out)+`"}`)
	}
}

// Only a refusal from before the run leads on to the next device.
func TestClientTriesTheNextDevice(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	for _, tc := range []struct {
		name   string
		first  func(http.ResponseWriter, *Request)
		status int
		runs   string
	}{
		{"cannot open sealed chat", plainly(415, "unsupported_media_type"), 200, "a b"},
		{"opened it, wrong type", sealedError(415, "unsupported_media_type"), 415, "a"},
		{"failed in the run", sealedError(500, "inference_failed"), 500, "a"},
		{"lost in the run", plainly(502, "peer_unavailable"), 502, "a"},
		{"too late", plainly(504, "timeout"), 504, "a"},
		{"busy", plainly(429, "busy"), 429, "a"},
	} {
		h, c := newDeviceHub(t, now, "a", "b")
		h.devices[0].answer = tc.first
		a, err := c.Run(t.Context(), "m", "text/plain", []byte("x"))
		if err != nil || a.Status != tc.status || h.ran() != tc.runs || h.keys != 1 {
			t.Errorf("%s: %+v %v, runs %v, key lists %d", tc.name, a, err, h.ran(), h.keys)
		}
		if tc.status == 200 && string(a.Body) != "ran on b" {
			t.Errorf("%s: %q", tc.name, a.Body)
		}
	}

	// No device is left: the refusal itself is the answer.
	h, c := newDeviceHub(t, now, "a", "b")
	h.devices[0].answer, h.devices[1].answer = plainly(415, "unsupported_media_type"), plainly(415, "unsupported_media_type")
	if a, err := c.Run(t.Context(), "m", "text/plain", nil); err != nil || a.Status != 415 || h.ran() != "a b" {
		t.Errorf("both refuse: %+v %v %v", a, err, h.ran())
	}

	// A device without a pin is never next, and neither is a second one under trust on first use.
	for _, tofu := range []bool{false, true} {
		h, c := newDeviceHub(t, now, "a", "b")
		h.devices[0].answer, c.TrustOnFirstUse = plainly(415, "unsupported_media_type"), tofu
		delete(c.Pins, "b")
		if tofu {
			c.Pins = nil
		}
		if a, err := c.Run(t.Context(), "m", "text/plain", nil); err != nil || a.Status != 415 || h.ran() != "a" {
			t.Errorf("trust on first use %v: %+v %v %v", tofu, a, err, h.ran())
		}
	}
}

// Trust on first use goes on after the first device (docs/PROXY.md): a new one is trusted when no known one is offered
// with it. Never trusted: a new device next to a known one, and a known name with another device key.
func TestClientTrustsEachDeviceOfferedAlone(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	h, c := newDeviceHub(t, now, "a", "b", "c")
	c.Pins, c.TrustOnFirstUse = nil, true
	a, b, other := h.devices[0], h.devices[1], h.devices[2]
	for _, offer := range [][]*device{{a}, {b}, {other, b}} {
		h.list = func() []*device { return offer }
		if r, err := c.Run(t.Context(), "m", "text/plain", nil); err != nil || r.Status != 200 {
			t.Errorf("%d offered: %+v %v", len(offer), r, err)
		}
	}
	h.list = func() []*device { return []*device{newDevice("a", now)} }
	if _, err := c.Run(t.Context(), "m", "text/plain", nil); !errors.Is(err, ErrMismatch) {
		t.Errorf("a's name with another key: %v", err)
	}
	if p := c.Pinned(); h.ran() != "a b b" || len(p) != 2 || p["a"] != a.bundle.Fingerprint() || p["b"] != b.bundle.Fingerprint() {
		t.Errorf("runs %s, trusted %v", h.ran(), p)
	}
}

func TestClientFetchesKeysAgain(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	h, c := newDeviceHub(t, now, "a", "b")
	h.onKeys = func(n int) {
		if n == 1 {
			h.devices[0].rotate(now) // restarted after the list was read
		}
	}
	if a, err := c.Run(t.Context(), "m", "text/plain", nil); err != nil || string(a.Body) != "ran on a" || h.ran() != "? a" || h.keys != 2 {
		t.Errorf("rotated key: %+v %v, runs %v, key lists %d", a, err, h.ran(), h.keys)
	}

	// A hub that keeps naming a key nobody holds: one new list, then the next device, no loop.
	h, c = newDeviceHub(t, now, "a", "b")
	gone := *h.devices[0]
	gone.rotate(now)
	h.list = func() []*device { return []*device{&gone, h.devices[1]} }
	if a, err := c.Run(t.Context(), "m", "text/plain", nil); err != nil || string(a.Body) != "ran on b" || h.ran() != "? b" || h.keys != 2 {
		t.Errorf("stale list: %+v %v, runs %v, key lists %d", a, err, h.ran(), h.keys)
	}

	// A hub whose every list names a new key that nobody holds: one new list, then the refusal.
	h, c = newDeviceHub(t, now, "a")
	h.onKeys = func(n int) {
		if n < 5 {
			h.devices[0].rotate(now)
		}
	}
	if a, err := c.Run(t.Context(), "m", "text/plain", nil); err != nil || a.Code() != "job_key_unknown" || h.ran() != "? ?" || h.keys != 2 {
		t.Errorf("always a new key: %+v %v, runs %v, key lists %d", a, err, h.ran(), h.keys)
	}
}

func TestClientErrorsSayWhetherItRan(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	h, c := newDeviceHub(t, now, "a")
	h.devices[0].answer = func(w http.ResponseWriter, _ *Request) { panic(http.ErrAbortHandler) } // the connection breaks
	if _, err := c.Run(t.Context(), "m", "text/plain", nil); !errors.Is(err, ErrOutcomeUnknown) || h.ran() != "a" {
		t.Errorf("no answer: %v, runs %v", err, h.ran())
	}
	h.devices[0].answer = func(w http.ResponseWriter, _ *Request) { w.WriteHeader(524); io.WriteString(w, "<html>") } // a reverse proxy's page
	if _, err := c.Run(t.Context(), "m", "text/plain", nil); !errors.Is(err, ErrOutcomeUnknown) {
		t.Errorf("not the hub's answer: %v", err)
	}
	h.devices[0].answer = func(w http.ResponseWriter, r *Request) {
		w.Header().Set("Retry-After", "7")
		plainly(429, "busy")(w, r)
	}
	if a, err := c.Run(t.Context(), "m", "text/plain", nil); err != nil || a.RetryAfter != "7" || a.Code() != "busy" {
		t.Errorf("busy: %+v %v", a, err)
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "9")
		plainly(429, "rate_limited")(w, nil)
	}))
	defer ts.Close()
	c.Hub = ts.URL
	var ke *KeysError
	if _, err := c.Run(t.Context(), "m", "text/plain", nil); !errors.As(err, &ke) || ke.Status != 429 || ke.RetryAfter != "9" || !strings.Contains(string(ke.Body), "rate_limited") {
		t.Errorf("key list refused: %v", err)
	}
	ts.Close()
	if _, err := c.Run(t.Context(), "m", "text/plain", nil); err == nil || errors.Is(err, ErrOutcomeUnknown) {
		t.Errorf("hub away: %v", err)
	}
}
