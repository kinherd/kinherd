// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/guest"
	"kinherd.dev/hub/node-linux/internal/hub"
	"kinherd.dev/hub/node-linux/internal/llm"
	"kinherd.dev/hub/node-linux/internal/pkg"
	"kinherd.dev/hub/node-linux/internal/runtime"
)

// linkHub is a hub's node link: it welcomes every node with a token it knows, and keeps what the node sends.
type linkHub struct {
	*httptest.Server
	t      *testing.T
	frames chan map[string]any
	conns  chan *websocket.Conn
	files  map[string][]byte // packages
	extra  string            // more fields of the welcome

	mu    sync.Mutex
	token string
	dials []string        // the token of each dial
	gets  []string        // other requests
	down  bool            // a proxy answers for it
	dead  *websocket.Conn // what comes over it is lost
}

func newLinkHub(t *testing.T, tls bool) *linkHub {
	h := &linkHub{t: t, token: "sk-node", frames: make(chan map[string]any, 1000), conns: make(chan *websocket.Conn, 10)}
	f := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		h.mu.Lock()
		ok, down := token == h.token, h.down
		if strings.HasSuffix(r.URL.Path, "/connect") {
			h.dials = append(h.dials, token)
		} else {
			h.gets = append(h.gets, r.URL.Path)
		}
		h.mu.Unlock()
		if down {
			http.Error(w, "no hub", 503)
			return
		}
		if !ok {
			http.Error(w, `{"error":{"code":"unauthorized"}}`, 401)
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/connect") {
			h.mu.Lock()
			b := h.files[path.Base(r.URL.Path)]
			h.mu.Unlock()
			if b != nil {
				_, _ = w.Write(b)
				return
			}
			http.NotFound(w, r)
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		c.SetReadLimit(1 << 20)
		for first := true; ; first = false {
			_, b, err := c.Read(r.Context())
			if err != nil {
				return
			}
			var m map[string]any
			_ = json.Unmarshal(b, &m)
			h.mu.Lock()
			lost := h.dead == c
			h.mu.Unlock()
			if lost {
				continue
			}
			h.frames <- m
			if first {
				h.send(c, `{"type":"welcome","hub":"hub","heartbeatSec":30,"node":"box","maxInFlight":1`+h.extra+`}`)
				h.conns <- c
			}
		}
	})
	if tls {
		h.Server = httptest.NewTLSServer(f)
	} else {
		h.Server = httptest.NewServer(f)
	}
	t.Cleanup(h.Close)
	return h
}

func (h *linkHub) send(c *websocket.Conn, frame string) {
	if err := c.Write(context.Background(), websocket.MessageText, []byte(frame)); err != nil {
		h.t.Errorf("hub: %v", err)
	}
}

// set changes the hub's answers.
func (h *linkHub) set(down bool, files map[string][]byte) {
	h.mu.Lock()
	h.down, h.files = down, files
	h.mu.Unlock()
}

// next is the node's next frame that ok accepts.
func (h *linkHub) next(what string, ok func(map[string]any) bool) map[string]any {
	h.t.Helper()
	late := time.After(10 * time.Second)
	for {
		select {
		case m := <-h.frames:
			if ok(m) {
				return m
			}
		case <-late:
			h.t.Fatalf("no %s from the node", what)
		}
	}
}

func noModels(m map[string]any) bool {
	models, _ := m["models"].([]any)
	return m["type"] == "heartbeat" && len(models) == 0
}

// servingNode is twoKeyNode with a policy that always serves, paired with h and its pairing on disk.
func servingNode(t *testing.T, h *linkHub) *Node {
	t.Helper()
	t.Setenv("AIGW_MDNS", "off")
	t.Setenv("AIGW_SEALING", "off")
	n, p, creds := twoKeyNode(t)
	creds.WSURL = "ws" + strings.TrimPrefix(h.URL, "http") + "/v1/nodes/connect"
	creds.Pin.Link = hub.Origin(creds.WSURL)
	n.Settings.Policy = guest.Policy{MaxOtherCPUPercent: 1e6, CheckSeconds: 0.5}
	if err := config.SaveCredentials(p, creds); err != nil {
		t.Fatal(err)
	}
	return n
}

// serve runs n until the test ends; the channel gets what Serve returned.
func serve(t *testing.T, n *Node) (stop func(), ended <-chan error) {
	ctx, cancel := context.WithCancel(context.Background())
	done, c := make(chan struct{}), make(chan error, 1)
	go func() {
		defer close(done)
		c <- n.Serve(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Error("the node does not stop")
		}
	})
	return cancel, c
}

func wait(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 1000 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out: %s", what)
}

// blockedRun makes runs of a model wait until release is closed; started gets one entry per run.
func blockedRun(t *testing.T) (started chan struct{}, release chan struct{}) {
	fakeModels(t)
	started, release = make(chan struct{}, 10), make(chan struct{})
	run := runModel
	runModel = func(m *runtime.Model, ctx context.Context, b []byte) (*runtime.Result, error) {
		started <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return run(m, ctx, b)
	}
	return started, release
}

func job(id string) string {
	return `{"type":"run","id":"` + id + `","model":"pkg-c","contentType":"image/jpeg","bodyB64":"` + base64.StdEncoding.EncodeToString([]byte{1}) + `"}`
}

// A node that is told to stop says so, and ends when its running job has answered.
func TestStopLetsTheJobFinish(t *testing.T) {
	h := newLinkHub(t, false)
	n := servingNode(t, h)
	started, release := blockedRun(t)
	stop, ended := serve(t, n)
	c := <-h.conns
	h.send(c, job("j1"))
	<-started
	stop()
	h.next("empty model list", noModels)
	select {
	case err := <-ended:
		t.Fatalf("stopped with a running job: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	if m := h.next("result", func(m map[string]any) bool { return m["id"] == "j1" }); m["status"] != 200.0 {
		t.Errorf("result %v", m)
	}
	if err := <-ended; err != nil {
		t.Error(err)
	}
	var st Status
	b, _ := os.ReadFile(filepath.Join(n.Paths.State, "status.json"))
	if json.Unmarshal(b, &st) != nil || st.Link.State != hub.StateStopped || st.Link.Served != 1 {
		t.Errorf("status.json %s", b)
	}
}

// While its last job runs, a stopping node says that it does not serve, also after the next look at the machine, and
// starts no recipe.
func TestStoppingNodeDoesNotServe(t *testing.T) {
	h := newLinkHub(t, false)
	n := servingNode(t, h)
	on := true
	n.Settings.AutoApplyRecipes = &on
	started, release := blockedRun(t)
	stop, ended := serve(t, n)
	c := <-h.conns
	h.send(c, job("j1"))
	<-started
	stop()
	m := h.next("empty model list", noModels)
	if p, _ := m["protections"].(map[string]any); p["serving"] != false || p["reason"] != "stopping once the running jobs are done" {
		t.Errorf("protections %v", p)
	}
	wait(t, "the stop in status.json", func() bool {
		var st Status
		b, _ := os.ReadFile(filepath.Join(n.Paths.State, "status.json"))
		return json.Unmarshal(b, &st) == nil && !st.Policy.Serving && strings.HasPrefix(st.Policy.Reason, "stopping")
	})
	n.SetDecision(guest.Decision{Serving: true, Reason: "serving"})
	if p := n.Status().Policy; p.Serving || !strings.HasPrefix(p.Reason, "stopping") {
		t.Errorf("policy %+v", p)
	}
	h.send(c, recipesFrame(t, goodRecipe))
	wait(t, "the recipe", func() bool { return n.Status().Recipe != "" })
	time.Sleep(100 * time.Millisecond)
	if st := n.readRecipeState(); st.Try != nil {
		t.Errorf("a stopping node tried the recipe: %+v", st.Try)
	}
	close(release)
	if m := h.next("result", func(m map[string]any) bool { return m["id"] == "j1" }); m["status"] != 200.0 {
		t.Errorf("result %v", m)
	}
	if err := <-ended; err != nil {
		t.Error(err)
	}
}

// A chat model that is still on its way when the node is told to stop does not start any more, also after the next
// look at the machine; one that serves goes on for the running jobs.
func TestStoppingNodeStartsNoModel(t *testing.T) {
	h := newLinkHub(t, false)
	n := servingNode(t, h)
	health := func(code int) *llm.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }))
		t.Cleanup(srv.Close)
		return llm.New(llm.Config{ID: fmt.Sprint("m", code), URL: srv.URL}, n.Log)
	}
	loading, serving := health(503), health(200)
	n.llms = []*llm.Server{loading, serving}
	started, release := blockedRun(t)
	stop, ended := serve(t, n)
	c := <-h.conns
	h.send(c, job("j1"))
	<-started
	wait(t, "the chat model that serves", serving.Ready)
	if !loading.Active() {
		t.Fatal("the other chat model is not on its way")
	}
	stop()
	wait(t, "the end of the start", func() bool { return !loading.Active() })
	n.SetDecision(guest.Decision{Serving: true, Reason: "serving"})
	if loading.Active() || !serving.Active() {
		t.Errorf("after the stop: loading model active %v, serving model active %v", loading.Active(), serving.Active())
	}
	close(release)
	if err := <-ended; err != nil {
		t.Error(err)
	}
}

// Hurry ends the wait; without a job there is none.
func TestStopInAHurry(t *testing.T) {
	h := newLinkHub(t, false)
	n := servingNode(t, h)
	hurry := make(chan struct{})
	n.Hurry = hurry
	started, _ := blockedRun(t)
	stop, ended := serve(t, n)
	c := <-h.conns
	h.send(c, job("j1"))
	<-started
	stop()
	h.next("empty model list", noModels)
	close(hurry)
	select {
	case <-ended:
	case <-time.After(8 * time.Second):
		t.Fatal("still waiting for the job")
	}
}

// Another pairing on disk ends Serve, so the node starts again with it; the node does not write its old one back.
func TestNewPairingEndsServe(t *testing.T) {
	h := newLinkHub(t, false)
	h.token = "sk-new" // the hub has revoked the old one
	n := servingNode(t, h)
	n.WatchPairing = true
	_, ended := serve(t, n)
	wait(t, "the refused dial", func() bool { h.mu.Lock(); defer h.mu.Unlock(); return len(h.dials) > 0 })
	creds := *n.Creds
	creds.Token = "sk-new"
	if err := config.SaveCredentials(n.Paths, &creds); err != nil {
		t.Fatal(err)
	}
	n.updateCreds(func(c *config.Credentials) { c.NodeName = "old" }) // a late frame for the old pairing
	select {
	case err := <-ended:
		if !errors.Is(err, ErrRepaired) {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the node goes on with the old pairing")
	}
	got, err := config.LoadCredentials(n.Paths)
	if err != nil || got.Token != "sk-new" || got.NodeName == "old" {
		t.Fatalf("credentials.json %+v, %v", got, err)
	}
	n2, err := New(n.Paths, n.Settings, got, n.Log, "test") // as the process does then
	if err != nil {
		t.Fatal(err)
	}
	serve(t, n2)
	<-h.conns
	h.mu.Lock()
	defer h.mu.Unlock()
	if last := h.dials[len(h.dials)-1]; last != "sk-new" {
		t.Errorf("dials %v", h.dials)
	}
}

// A reset ends Serve; a file that cannot be read, or one look, does not, and an update trial never looks.
func TestPairingChange(t *testing.T) {
	n := servingNode(t, newLinkHub(t, false))
	file := filepath.Join(n.Paths.Config, "credentials.json")
	good, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	look := func(want ...error) {
		t.Helper()
		for i, w := range want {
			if got := n.pairingChange(); got != w {
				t.Fatalf("look %d: %v, want %v", i+1, got, w)
			}
		}
	}
	write := func(b string) {
		if err := os.WriteFile(file, []byte(b), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	look(nil, nil)
	write("{")
	look(nil, nil, nil)
	write(`{"wsUrl":"ws://x"}`) // no token
	look(nil, nil, nil)
	write(strings.Replace(string(good), "sk-node", "sk-b", 1))
	look(nil)
	write(string(good))
	look(nil, nil)
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	look(nil, ErrReset)

	h := newLinkHub(t, false)
	n = servingNode(t, h)
	stop, ended := serve(t, n) // WatchPairing is off, as in an update trial
	<-h.conns
	if err := config.RemoveCredentials(n.Paths); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-ended:
		t.Fatalf("ended: %v", err)
	case <-time.After(1500 * time.Millisecond):
	}
	stop()
	if err := <-ended; err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(filepath.Join(n.Paths.Config, "credentials.json")); !os.IsNotExist(err) {
		t.Errorf("the pairing is back: %v", err)
	}
}

// A paused node looks at the machine less often, a serving one as often as the policy says.
func TestSampleEvery(t *testing.T) {
	for _, x := range []struct {
		check   time.Duration
		serving bool
		want    time.Duration
	}{{2 * time.Second, true, 2 * time.Second}, {2 * time.Second, false, pausedEvery}, {time.Minute, false, time.Minute}} {
		if got := sampleEvery(x.check, x.serving); got != x.want {
			t.Errorf("sampleEvery(%s, %v) = %s", x.check, x.serving, got)
		}
	}
}

// status.json follows the link at once, and is otherwise written every statusEvery.
func TestStatusFileWrites(t *testing.T) {
	h := newLinkHub(t, false)
	n := servingNode(t, h)
	n.Settings.Policy.CheckSeconds = 60
	fakeModels(t)
	serve(t, n)
	c := <-h.conns
	read := func() (st Status) {
		b, _ := os.ReadFile(filepath.Join(n.Paths.State, "status.json"))
		_ = json.Unmarshal(b, &st)
		return st
	}
	wait(t, "connected in status.json", func() bool { return read().Link.State == hub.StateConnected })
	if l := read().Link.Limit; l != 1 {
		t.Errorf("jobs at once: %d, the hub allows 1", l)
	}
	at := read().UpdatedAt
	time.Sleep(lookEvery + time.Second/2)
	if now := read().UpdatedAt; !now.Equal(at) {
		t.Errorf("written again after %s without a change", now.Sub(at))
	}
	h.send(c, job("j1"))
	wait(t, "the job in status.json", func() bool { return read().Link.Served == 1 })
}

// Many quick jobs write status.json a few times, not once each, and the last counters still get into it.
func TestManyJobsFewStatusWrites(t *testing.T) {
	const jobs = 200
	h := newLinkHub(t, false)
	n := servingNode(t, h)
	n.Settings.Policy.CheckSeconds = 60
	fakeModels(t)
	serve(t, n)
	c := <-h.conns
	file := filepath.Join(n.Paths.State, "status.json")
	read := func() (st Status) {
		b, _ := os.ReadFile(file)
		_ = json.Unmarshal(b, &st)
		return st
	}
	wait(t, "connected in status.json", func() bool { return read().Link.State == hub.StateConnected })
	last, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	writes, start := 0, time.Now()
	for i := range jobs {
		id := fmt.Sprint("j", i)
		h.send(c, job(id))
		h.next("result", func(m map[string]any) bool { return m["type"] == "result" && m["id"] == id })
		if now, err := os.Stat(file); err == nil && !os.SameFile(now, last) { // each write is a new file
			writes, last = writes+1, now
		}
	}
	if most := 2 + int(time.Since(start)/jobsEvery); writes > most {
		t.Errorf("%d jobs in %s wrote status.json %d times, want at most %d", jobs, time.Since(start), writes, most)
	}
	wait(t, "the last job in status.json", func() bool { return read().Link.Served == jobs })
}

// A node that serves on battery too, and whether or not somebody uses the machine, starts no program to find out.
func TestNoLookForWhatThePolicyIgnores(t *testing.T) {
	bin := t.TempDir()
	asked := filepath.Join(bin, "asked")
	tools := []string{"loginctl"}
	if goruntime.GOOS == "darwin" {
		tools = append(tools, "ioreg", "pmset")
	}
	for _, name := range tools {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\necho "+name+" >>'"+asked+"'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	run := func(ask bool) {
		h := newLinkHub(t, false)
		n := servingNode(t, h)
		n.Settings.Policy.RequireIdle, n.Settings.Policy.RequireAC = ask, ask
		stop, ended := serve(t, n)
		<-h.conns // the first look at the machine comes before the link
		for _, name := range tools {
			if ask {
				wait(t, "a look with "+name, func() bool { b, _ := os.ReadFile(asked); return strings.Contains(string(b), name) })
			}
		}
		stop()
		<-ended
	}
	run(false)
	if b, err := os.ReadFile(asked); err == nil {
		t.Errorf("the node asked:\n%s", b)
	}
	run(true)
}

// Each new time to reconnect is worth a write: `status` shows it.
func TestSummaryFollowsTheRetryTime(t *testing.T) {
	n := testNode(t)
	link := &hub.Link{URL: "ws://127.0.0.1:1/v1/nodes/connect", Backend: n, Log: n.Log}
	n.link.Store(link)
	ctx, stop := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() { defer close(ended); link.Run(ctx) }()
	defer func() { stop(); <-ended }()
	var at time.Time
	retry := func() string {
		wait(t, "a retry time", func() bool {
			st := link.Status()
			return st.State == hub.StateBackoff && !st.RetryAt.Equal(at)
		})
		at = link.Status().RetryAt
		return n.summary()
	}
	if first := retry(); retry() == first {
		t.Errorf("the same summary for two retry times: %s", first)
	}
}

// The hub hears at once that a chat model has loaded, not at the next look around.
func TestLoadedChatModelIsToldAtOnce(t *testing.T) {
	h := newLinkHub(t, false)
	up := make(chan struct{})
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-up
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer engine.Close()
	old := servingNode(t, h)
	old.Settings.LLM = []llm.Config{{ID: "chat", URL: engine.URL}}
	n, err := New(old.Paths, old.Settings, old.Creds, old.Log, "test")
	if err != nil {
		t.Fatal(err)
	}
	n.Settings.Policy.CheckSeconds = 60
	serve(t, n)
	<-h.conns
	close(up)
	start := time.Now()
	h.next("chat model", func(m map[string]any) bool {
		b, _ := json.Marshal(m["models"])
		return strings.Contains(string(b), `"chat"`)
	})
	if took := time.Since(start); took > lookEvery*3/4 {
		t.Errorf("after %s", took)
	}
}

// On the LAN link, packages and the revocation list come from there too: nothing asks the public address.
func TestLANServesPackages(t *testing.T) {
	lan, public := newLinkHub(t, true), newLinkHub(t, false)
	n := servingNode(t, public)
	fakeModels(t)
	on := true
	n.Settings.AutoApplyRecipes = &on
	lan.files = testPackage(t, "pkg-c", seedKey(200))
	pin := sha256.Sum256(lan.Certificate().Raw)
	n.Creds.LAN = []hub.Endpoint{{URL: "wss" + strings.TrimPrefix(lan.URL, "https") + "/v1/nodes/connect", CertSHA256: hex.EncodeToString(pin[:])}}
	serve(t, n)
	c := <-lan.conns
	recipe, _ := json.Marshal(map[string]any{"type": "recipes", "recipes": []json.RawMessage{signRecipe(t, seedKey(200), goodRecipe)}})
	lan.send(c, string(recipe))
	if m := lan.next("recipe status", func(m map[string]any) bool { return m["type"] == "recipeStatus" }); m["status"] != "applied" {
		t.Errorf("recipe status %v", m)
	}
	lan.mu.Lock()
	defer lan.mu.Unlock()
	public.mu.Lock()
	defer public.mu.Unlock()
	if !slices.Contains(lan.gets, "/v1/revocations") || !slices.Contains(lan.gets, "/v1/packages/pkg-c/1.0/manifest.json") || len(public.dials)+len(public.gets) != 0 {
		t.Errorf("LAN %v; public %v %v", lan.gets, public.dials, public.gets)
	}
}

func recipesFrame(t *testing.T, doc string) string {
	b, _ := json.Marshal(map[string]any{"type": "recipes", "recipes": []json.RawMessage{signRecipe(t, seedKey(200), doc)}})
	return string(b)
}

// A recipe that is due while the hub is away is not tried, so no try counts; it is applied once the hub is back and
// has sent its lists.
func TestRecipeWaitsForTheLink(t *testing.T) {
	h := newLinkHub(t, false)
	n := servingNode(t, h)
	on := true
	n.Settings.AutoApplyRecipes = &on
	fakeModels(t)
	serve(t, n)
	c := <-h.conns
	status := func(m map[string]any) bool { return m["type"] == "recipeStatus" }
	h.send(c, recipesFrame(t, goodRecipe)) // before its package is there
	if m := h.next("recipe status", status); m["status"] != "failed" {
		t.Fatalf("recipe status %v", m)
	}
	settle(n)
	st := n.readRecipeState() // as if that was long ago
	st.Try.At = st.Try.At.Add(-time.Hour)
	n.saveRecipeState(st)
	look := func(when string) {
		t.Helper()
		due(n)
		n.startRecipe()
		time.Sleep(100 * time.Millisecond)
		settle(n)
		if got := n.readRecipeState().Try; got == nil || got.Count != 1 {
			t.Errorf("%s: try %+v", when, got)
		}
	}
	h.set(true, nil)
	c.CloseNow()
	wait(t, "the lost link", func() bool { return n.link.Load().Status().State == hub.StateBackoff })
	look("without the hub")
	h.set(false, testPackage(t, "pkg-c", seedKey(200)))
	c = <-h.conns
	wait(t, "the link", func() bool { return n.link.Load().Status().State == hub.StateConnected })
	look("before the hub's lists")
	h.send(c, recipesFrame(t, goodRecipe))
	for _, want := range []string{"failed", "applied"} { // the last status again, then the new one
		if m := h.next("recipe status", status); m["status"] != want {
			t.Errorf("recipe status %v, want %s", m, want)
		}
	}
}

// The link is lost while a recipe applies, and the node notices at once or only later: the hub hears how it ended, and
// gets its benchmark, with the next connection, and hears it once.
func TestRecipeStatusAfterTheLinkWasDown(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(fmt.Sprintf("noticed late %v", late), func(t *testing.T) {
			h := newLinkHub(t, false)
			h.files = testPackage(t, "pkg-c", seedKey(200))
			n := servingNode(t, h)
			on := true
			n.Settings.AutoApplyRecipes = &on
			fakeModels(t)
			c, load := (*websocket.Conn)(nil), loadModel
			loadModel = func(p *pkg.Package, o runtime.LoadOptions) (*runtime.Model, error) {
				if late {
					h.mu.Lock()
					h.dead = c
					h.mu.Unlock()
				} else {
					h.set(true, nil)
					c.CloseNow()
					wait(t, "the lost link", func() bool { return n.link.Load().Status().State == hub.StateBackoff })
				}
				return load(p, o)
			}
			serve(t, n)
			c = <-h.conns
			h.send(c, recipesFrame(t, goodRecipe))
			wait(t, "the end of the try", func() bool { return n.readRecipeState().Status == "applied" })
			settle(n)
			h.set(false, nil)
			c.CloseNow()
			c = <-h.conns
			h.next("benchmark", func(m map[string]any) bool { return m["type"] == "benchmark" }) // after the welcome
			h.send(c, recipesFrame(t, goodRecipe))
			status := func(m map[string]any) bool { return m["type"] == "recipeStatus" }
			if m := h.next("recipe status", status); m["recipe"] != "r" || m["status"] != "applied" || !strings.Contains(fmt.Sprint(m["notes"]), "p50 invoke") {
				t.Errorf("recipe status %v", m)
			}
			h.send(c, recipesFrame(t, goodRecipe))
			h.send(c, job("j1"))
			if m := h.next("answer", func(m map[string]any) bool { return status(m) || m["id"] == "j1" }); status(m) {
				t.Errorf("told again: %v", m)
			}
		})
	}
}
