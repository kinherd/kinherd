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
