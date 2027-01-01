// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/store"
)

// deviceOfAccount is an account with one device key.
func deviceOfAccount(t *testing.T) (e *env, u store.User, id int64, token string) {
	t.Helper()
	e = accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	u = e.mkAccount("alice")
	k, token, err := e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: "alice.tv", Kind: store.KindNode, Owner: u.Owner, RatePerMin: 100000})
	if err != nil {
		t.Fatal(err)
	}
	return e, u, k.ID, token
}

// dialNode opens a node connection without its hello; the status is the answer's when the hub refuses it.
func dialNode(t *testing.T, e *env, token string) (*websocket.Conn, int) {
	t.Helper()
	c, res, err := websocket.Dial(context.Background(), fakenode.URL(e.ts.URL), &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}})
	if err != nil {
		if res == nil {
			t.Fatal(err)
		}
		return nil, res.StatusCode
	}
	t.Cleanup(func() { _ = c.CloseNow() })
	return c, 101
}

func online(e *env, keyID int64) bool {
	for _, n := range e.srv.nodes.WSNodes() {
		if n.KeyID == keyID {
			return true
		}
	}
	return false
}

// permutations of s.
func permutations(s []string) [][]string {
	if len(s) < 2 {
		return [][]string{append([]string(nil), s...)}
	}
	var out [][]string
	for i := range s {
		rest := append(append([]string(nil), s[:i]...), s[i+1:]...)
		for _, p := range permutations(rest) {
			out = append(out, append([]string{s[i]}, p...))
		}
	}
	return out
}

// Switching an account off and on again leaves its devices as they were, in whatever order the periodic look at the keys
// and the disconnect come between: disabled is a state of a key, only revoked is final.
func TestDisabledDeviceComesBack(t *testing.T) {
	e, u, id, token := deviceOfAccount(t)
	set := func(status string, on bool) {
		if err := e.st.SetUserStatus(u.ID, status); err != nil {
			t.Fatal(err)
		}
		if _, err := e.st.SetOwnerKeysEnabled(u.Owner, on); err != nil {
			t.Fatal(err)
		}
		e.srv.auth.Invalidate()
	}
	steps := map[string]func(){
		"disable":    func() { set(store.UserDisabled, false) },
		"tick":       func() { e.srv.nodes.Revalidate(e.srv.keyActive) },
		"disconnect": func() { e.srv.nodes.DisconnectKey(id) },
		"enable":     func() { set(store.UserActive, true) },
	}
	for _, order := range permutations([]string{"disable", "tick", "disconnect", "enable"}) {
		for _, attached := range []bool{true, false} {
			name := strings.Join(order, ", ")
			if !attached {
				name += ", during the connect"
			}
			c, st := dialNode(t, e, token)
			if st != 101 {
				t.Fatalf("%s: the device cannot connect before: %d", name, st)
			}
			if attached {
				sayHello(t, c)
				waitFor(t, "the device", func() bool { return online(e, id) })
			}
			enabled := true
			for _, s := range order {
				steps[s]()
				if s == "disable" || s == "enable" {
					enabled = s == "enable"
				}
			}
			if !enabled {
				steps["tick"]()
				if _, st := dialNode(t, e, token); online(e, id) || st != 401 {
					t.Errorf("%s: a disabled device is online (%v) or connects (%d)", name, online(e, id), st)
				}
				steps["enable"]()
			}
			_ = c.CloseNow()
			c, st = dialNode(t, e, token)
			if st != 101 {
				t.Fatalf("%s: refused after the account is on again: %d", name, st)
			}
			sayHello(t, c)
			if typ, _, err := nextFrame(c, 5*time.Second); err != nil || typ != "welcome" {
				t.Fatalf("%s: refused after the account is on again: %q %v", name, typ, err)
			}
			_ = c.CloseNow()
			waitFor(t, "the device to go", func() bool { return !online(e, id) })
		}
	}

	// A revoked key stays refused, whatever happens to the account.
	c, _ := dialNode(t, e, token)
	sayHello(t, c)
	waitFor(t, "the device", func() bool { return online(e, id) })
	if err := e.st.RevokeKey(id); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"tick", "disable", "tick", "disconnect", "enable", "tick"} {
		steps[s]()
	}
	if _, st := dialNode(t, e, token); online(e, id) || st != 401 {
		t.Errorf("a revoked device is online (%v) or connects (%d)", online(e, id), st)
	}
}

// Devices that connect while their account is switched off do not stay online, and come back with the account.
func TestDisableRacesTheConnect(t *testing.T) {
	e, u, id, token := deviceOfAccount(t)
	rounds := 200
	if testing.Short() {
		rounds = 20
	}
	for i := range rounds {
		conns := make(chan *websocket.Conn, 4)
		var wg sync.WaitGroup
		for range cap(conns) {
			wg.Go(func() {
				c, res, err := websocket.Dial(context.Background(), fakenode.URL(e.ts.URL), &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}})
				if err != nil {
					if res == nil || res.StatusCode != 401 {
						t.Errorf("round %d: %v", i, err)
					}
					return
				}
				conns <- c
				_ = c.Write(context.Background(), websocket.MessageText, []byte(`{"type":"hello","models":[]}`))
				_, _, _ = nextFrame(c, 5*time.Second) // the welcome or the close
			})
		}
		time.Sleep(time.Duration(i%50) * 20 * time.Microsecond)
		if _, _, err := e.srv.setAccountEnabled("", u.ID, false); err != nil {
			t.Fatal(err)
		}
		wg.Wait()
		for end := time.Now().Add(2 * time.Second); online(e, id); time.Sleep(time.Millisecond) { // a closed session may still be on its way out
			if time.Now().After(end) {
				t.Fatalf("round %d: a disabled device stays online", i)
			}
		}
		if _, _, err := e.srv.setAccountEnabled("", u.ID, true); err != nil {
			t.Fatal(err)
		}
		close(conns)
		for c := range conns {
			_ = c.CloseNow()
		}
	}
	c, st := dialNode(t, e, token)
	if st != 101 {
		t.Fatalf("after the last round: %d", st)
	}
	sayHello(t, c)
	waitFor(t, "the device after the last round", func() bool { return online(e, id) })
}

// A registration whose body arrives after its account was switched off does not put the device online; it may register
// again once the account is on.
func TestRegistrationOfADisabledDevice(t *testing.T) {
	e, u, _, token := deviceOfAccount(t)
	body := `{"name":"tv","url":"https://127.0.0.1:9443","certSha256":"` + strings.Repeat("a", 64) + `","callbackToken":"` + strings.Repeat("c", 40) +
		`","models":[{"id":"yolo","version":"2","task":"image-classification","state":"loaded"}]}`
	half := make(chan struct{})
	pr, pw := io.Pipe()
	go func() {
		_, _ = io.WriteString(pw, body[:10])
		<-half
		_, _ = io.WriteString(pw, body[10:])
		_ = pw.Close()
	}()
	req, _ := http.NewRequest("POST", e.ts.URL+"/v1/nodes/register", pr)
	req.ContentLength = int64(len(body))
	req.Header.Set("Authorization", "Bearer "+token)
	status := make(chan int, 1)
	go func() {
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			status <- 0
			return
		}
		_ = res.Body.Close()
		status <- res.StatusCode
	}()
	time.Sleep(200 * time.Millisecond) // the request is past its authentication
	if _, _, err := e.srv.setAccountEnabled("", u.ID, false); err != nil {
		t.Fatal(err)
	}
	close(half)
	if st := <-status; st != 403 || e.srv.nodes.Has("yolo") {
		t.Errorf("switched off: %d, online %v", st, e.srv.nodes.Has("yolo"))
	}
	if _, _, err := e.srv.setAccountEnabled("", u.ID, true); err != nil {
		t.Fatal(err)
	}
	if r := e.do("POST", "/v1/nodes/register", token, []byte(body)); r.status != 200 || !e.srv.nodes.Has("yolo") {
		t.Errorf("switched on again: %d %s", r.status, r.body)
	}
}
