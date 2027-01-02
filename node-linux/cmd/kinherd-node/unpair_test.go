// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/hub"
	"kinherd.dev/hub/node-linux/internal/node"
)

// unpairHub is a hub that pairs with the code GOOD and answers unpair requests with status (0: not at all); calls are
// its unpair requests, each with the token this machine has on disk at that moment.
type unpairHub struct {
	*httptest.Server
	status int
	mu     sync.Mutex
	calls  []string
}

func newUnpairHub(t *testing.T, p config.Paths, tls bool) *unpairHub {
	h := &unpairHub{status: 200}
	stop := make(chan struct{})
	f := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/nodes/unpair":
			disk := "none"
			if c, err := config.LoadCredentials(p); err == nil && c != nil {
				disk = c.Token
			}
			h.mu.Lock()
			h.calls = append(h.calls, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")+" on disk "+disk)
			h.mu.Unlock()
			if h.status == 0 {
				<-stop
				return
			}
			w.WriteHeader(h.status)
		case "POST /v1/nodes/pair":
			b := make([]byte, 64<<10)
			n, _ := r.Body.Read(b)
			if !strings.Contains(string(b[:n]), `"GOOD"`) {
				http.Error(w, `{"error":{"code":"forbidden","message":"wrong code"}}`, 403)
				return
			}
			w.WriteHeader(201)
			_, _ = w.Write([]byte(`{"nodeToken":"sk-new","name":"box-2","hubName":"hub","wsUrl":"ws` + strings.TrimPrefix(h.URL, "http") + `/v1/nodes/connect"}`))
		default:
			http.NotFound(w, r)
		}
	})
	if tls {
		h.Server = httptest.NewTLSServer(f)
	} else {
		h.Server = httptest.NewServer(f)
	}
	t.Cleanup(h.Close)
	t.Cleanup(func() { close(stop) })
	return h
}

func (h *unpairHub) wsURL() string {
	return "ws" + strings.TrimPrefix(h.URL, "http") + "/v1/nodes/connect"
}

func (h *unpairHub) said() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return strings.Join(h.calls, "; ")
}

func pairedAt(t *testing.T, p config.Paths, h *unpairHub) *config.Credentials {
	t.Helper()
	c := &config.Credentials{Hub: h.URL, WSURL: h.wsURL(), HubName: "hub", NodeName: "box", Token: "sk-old",
		Pin: hub.Pin{Pair: hub.Origin(h.URL), Link: hub.Origin(h.URL)}}
	if err := config.SaveCredentials(p, c); err != nil {
		t.Fatal(err)
	}
	return c
}

// shortWaits makes a hub that does not answer and a node that goes on cost little.
func shortWaits(t *testing.T) {
	a, b := letGoTime, unpairTime
	letGoTime, unpairTime = time.Second, 300*time.Millisecond
	t.Cleanup(func() { letGoTime, unpairTime = a, b })
}

// `reset` has the hub remove the key of this machine. Whatever the hub answers, the pairing is forgotten here.
func TestResetRemovesTheKeyOnTheHub(t *testing.T) {
	shortWaits(t)
	for _, x := range []struct {
		name   string
		status int // -1: the hub is gone
		want   string
	}{
		{"removed", 200, `The hub removed the old key of node "box".`},
		{"unknown", 401, `The hub does not accept the old key of node "box" any more: it was removed, or its account is switched off.`},
		{"older hub", 404, `did not confirm that it removed the old key of node "box": it answered 404 Not Found.`},
		{"database busy", 503, `did not confirm that it removed the old key of node "box": it answered 503 Service Unavailable.`},
		{"redirect", 302, `did not confirm that it removed the old key of node "box": it answered 302 Found.`},
		{"slow", 0, `did not confirm that it removed the old key of node "box": Post `},
		{"gone", -1, `did not confirm that it removed the old key of node "box": Post `},
	} {
		t.Run(x.name, func(t *testing.T) {
			p := pairedHome(t)
			h := newUnpairHub(t, p, false)
			h.status = x.status
			pairedAt(t, p, h)
			calls := "sk-old on disk none"
			if x.status < 0 {
				h.Close()
				calls = ""
			}
			var err error
			out := captureStdout(t, func() { err = cmdReset(nil) })
			if err != nil || !strings.Contains(out, x.want) {
				t.Errorf("%v\n%s", err, out)
			}
			if (x.status != 200) != strings.Contains(out, "If that node is still listed on "+h.URL) {
				t.Errorf("what to do:\n%s", out)
			}
			if h.said() != calls {
				t.Errorf("unpair requests: %q, want %q", h.said(), calls)
			}
			if _, err := os.Stat(filepath.Join(p.Config, "credentials.json")); !os.IsNotExist(err) {
				t.Errorf("still paired: %v", err)
			}
			out = captureStdout(t, func() { err = cmdReset(nil) })
			if err != nil || strings.Contains(out, "old key") || h.said() != calls {
				t.Errorf("a second reset: %v\n%s", err, out)
			}
		})
	}
}

// A token file nobody can read: reset deletes it as before and says what is left to do.
func TestResetWithoutAReadableKey(t *testing.T) {
	p := pairedHome(t)
	if err := os.WriteFile(filepath.Join(p.Config, "credentials.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	var err error
	out := captureStdout(t, func() { err = cmdReset(nil) })
	if err != nil || !strings.Contains(out, "remove this node on the hub yourself") {
		t.Errorf("%v\n%s", err, out)
	}
}

// `pair --again` removes the old key only once the new one is saved, and never when the pairing failed.
func TestPairAgainRemovesTheOldKey(t *testing.T) {
	shortWaits(t)
	p := pairedHome(t)
	h := newUnpairHub(t, p, false)
	pairedAt(t, p, h)
	var err error
	captureStdout(t, func() { err = cmdPair([]string{h.URL, "--again", "--code", "WRONG"}) })
	if err == nil || h.said() != "" {
		t.Fatalf("a refused code: %v, unpair requests %q", err, h.said())
	}
	if c, _ := config.LoadCredentials(p); c == nil || c.Token != "sk-old" {
		t.Fatalf("a refused code changed the pairing: %+v", c)
	}
	out := captureStdout(t, func() { err = cmdPair([]string{h.URL, "--again", "--code", "GOOD"}) })
	if err != nil || !strings.Contains(out, `The hub removed the old key of node "box".`) {
		t.Errorf("%v\n%s", err, out)
	}
	if h.said() != "sk-old on disk sk-new" {
		t.Errorf("unpair requests: %q", h.said())
	}
	h.status = 404
	out = captureStdout(t, func() { err = cmdPair([]string{h.URL, "--again", "--code", "GOOD"}) })
	if err != nil || !strings.Contains(out, `did not confirm that it removed the old key of node "box-2": it answered 404`) || !strings.Contains(out, "Next: kinherd-node install") {
		t.Errorf("an older hub: %v\n%s", err, out)
	}
}

// The first pairing of a machine has no old key.
func TestPairRemovesNothingTheFirstTime(t *testing.T) {
	p := pairedHome(t)
	h := newUnpairHub(t, p, false)
	if err := config.RemoveCredentials(p); err != nil {
		t.Fatal(err)
	}
	var err error
	out := captureStdout(t, func() { err = cmdPair([]string{h.URL, "--code", "GOOD"}) })
	if err != nil || strings.Contains(out, "old key") || h.said() != "" {
		t.Errorf("%v, unpair requests %q\n%s", err, h.said(), out)
	}
	if !strings.Contains(out, "Without the service: kinherd-node run --always (with --always it also answers on battery") {
		t.Errorf("how to start the node by hand: %s", out)
	}
}

// Without the hub's public address the request goes to its LAN address, and only to the pinned certificate.
func TestResetReachesTheHubOnTheLAN(t *testing.T) {
	shortWaits(t)
	for _, right := range []bool{true, false} {
		p := pairedHome(t)
		away, lan := newUnpairHub(t, p, false), newUnpairHub(t, p, true)
		c := pairedAt(t, p, away)
		away.Close()
		sum := sha256.Sum256(lan.Certificate().Raw)
		if !right {
			sum[0]++
		}
		c.LAN = []hub.Endpoint{{URL: lan.wsURL(), CertSHA256: hex.EncodeToString(sum[:])}}
		if err := config.SaveCredentials(p, c); err != nil {
			t.Fatal(err)
		}
		out := captureStdout(t, func() { _ = cmdReset(nil) })
		if got := lan.said() == "sk-old on disk none"; got != right || strings.Contains(out, "The hub removed") != right {
			t.Errorf("right certificate %v: unpair requests %q\n%s", right, lan.said(), out)
		}
	}
}

// A running node gets time to finish its jobs before the hub closes its connection, but not for ever.
func TestResetWaitsForTheRunningNode(t *testing.T) {
	shortWaits(t)
	for _, x := range []struct {
		name     string
		version  string
		stops    bool
		min, max time.Duration
	}{
		{"it ends", Version, true, 200 * time.Millisecond, 900 * time.Millisecond},
		{"it goes on", Version, false, time.Second, 5 * time.Second},
		{"an older one", "0.3.1", false, 0, 900 * time.Millisecond},
	} {
		t.Run(x.name, func(t *testing.T) {
			p := pairedHome(t)
			h := newUnpairHub(t, p, false)
			pairedAt(t, p, h)
			st := node.Status{PID: os.Getppid(), Version: x.version, StartedAt: time.Now().Add(-time.Hour), UpdatedAt: time.Now()} // a live process that is not this one
			write := func() {
				if err := config.WriteJSON(filepath.Join(p.State, "status.json"), st); err != nil {
					t.Error(err)
				}
			}
			write()
			ended := make(chan struct{})
			go func() {
				defer close(ended)
				time.Sleep(200 * time.Millisecond)
				if x.stops {
					st.Link.State = hub.StateStopped
					write()
				}
			}()
			begin := time.Now()
			out := captureStdout(t, func() { _ = cmdReset(nil) })
			if d := time.Since(begin); d < x.min || d > x.max || !strings.Contains(out, "The hub removed") {
				t.Errorf("after %s\n%s", d, out)
			}
			<-ended
		})
	}
}

// A terminal that closes, or Ctrl-C, while `reset` waits for the running node ends the wait, not the request to the hub.
func TestResetAsksTheHubWhenItIsStopped(t *testing.T) {
	shortWaits(t)
	letGoTime = time.Minute
	for _, sig := range []syscall.Signal{syscall.SIGHUP, syscall.SIGINT} {
		p := pairedHome(t)
		h := newUnpairHub(t, p, false)
		pairedAt(t, p, h)
		st := node.Status{PID: os.Getppid(), Version: Version, StartedAt: time.Now().Add(-time.Hour), UpdatedAt: time.Now()} // goes on
		if err := config.WriteJSON(filepath.Join(p.State, "status.json"), st); err != nil {
			t.Fatal(err)
		}
		guard := make(chan os.Signal, 1) // without the repair the test fails instead of ending
		signal.Notify(guard, sig)
		time.AfterFunc(time.Second, func() { _ = syscall.Kill(os.Getpid(), sig) })
		begin := time.Now()
		out := captureStdout(t, func() { _ = cmdReset(nil) })
		signal.Stop(guard)
		if d := time.Since(begin); d > 20*time.Second || h.said() != "sk-old on disk none" || !strings.Contains(out, "The hub removed") {
			t.Errorf("%v: after %s, unpair requests %q\n%s", sig, d, h.said(), out)
		}
	}
}
