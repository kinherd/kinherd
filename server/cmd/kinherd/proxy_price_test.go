// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/server"
	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/sealing"
)

// creditHub is a hosted hub with credits, 10 for a small request as the suggested price: bob uses carol's devices.
type creditHub struct {
	*hostedHub
	cfg        config.Config
	bob, carol int64
	table      int          // the version of the price table
	lists      atomic.Int32 // key lists since the last reset
	sent       atomic.Int32 // runs since then
	models     atomic.Int32 // lists of models since then
	at         int32        // before this run, when no other one is on its way,
	then       func()       // this happens
	idle       sync.RWMutex
}

func newCreditHub(t *testing.T) *creditHub {
	h := &creditHub{}
	h.hostedHub = newHostedHub(t, func(c *config.Config) {
		c.Market.Enabled, c.Market.PriceTable, c.Market.MinPrice, c.Market.MaxPrice = true, true, 1, 100
		c.Accounts.Enabled, c.Groups.Enabled = true, true
		c.DefaultRatePerMinute, c.Sealing.RatePerSec, c.Sealing.NodeRatePerSec = 1_000_000, 0, 0
		c.TrustedPrefixes = []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}
		h.cfg = *c
	})
	front := httptest.NewServer(h)
	t.Cleanup(front.Close)
	h.url = front.URL
	h.bob, h.carol = h.account("bob"), h.account("carol")
	h.suggest(10)
	if err := h.st.Grant(h.bob, 100_000*credits.Unit, "test", ""); err != nil {
		t.Fatal(err)
	}
	return h
}

// suggest pushes a table with this price for a small request.
func (h *creditHub) suggest(price int) {
	h.t.Helper()
	h.table++
	req, _ := http.NewRequest("PUT", h.url+"/v1/admin/credits/prices", strings.NewReader(fmt.Sprintf(
		`{"version":"%d","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"models":{"text":%d,"image":%[2]d,"labels":%[2]d,"odd":%[2]d}}`, h.table, price)))
	req.Header.Set("Authorization", "Bearer "+h.cfg.AdminKey)
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode != 200 {
		h.t.Fatalf("price table: %v %v", res, err)
	}
}

func (h *creditHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/v1/sealing/keys":
		h.lists.Add(1)
	case r.URL.Path == "/v1/models":
		h.models.Add(1)
	case strings.HasSuffix(r.URL.Path, "/run"):
		if h.sent.Add(1) == h.at {
			h.idle.Lock()
			h.then()
			h.idle.Unlock()
		}
		h.idle.RLock()
		defer h.idle.RUnlock()
	}
	h.srv.Handler().ServeHTTP(w, r)
}

func (h *creditHub) account(handle string) int64 {
	h.t.Helper()
	u, _, err := h.st.CreateAccount(store.NewAccount{Handle: handle, WebAuthnID: []byte(handle), Passkey: store.Passkey{CredentialID: []byte(handle), Data: []byte("{}")}})
	if err != nil {
		h.t.Fatal(err)
	}
	return u.Owner
}

// device connects a node of owner, on another network than the buyer's, and connects it again when the hub restarts.
func (h *creditHub) device(owner int64, name string, more ...protocol.Model) (keyID int64, fingerprint string) {
	h.t.Helper()
	k, secret, err := h.st.CreateKey(h.pep, store.NewKey{Name: name, Kind: store.KindNode, Owner: owner})
	if err != nil {
		h.t.Fatal(err)
	}
	o := fakenode.Options{HubURL: h.url, Token: secret, Features: []string{protocol.FeatureSealAlias}, Header: http.Header{"X-Forwarded-For": {"198.51.100.7"}},
		Models: []protocol.Model{{ID: "text", Version: "1", Task: "text-embedding", State: "loaded"}, {ID: "image", Version: "1", Task: "image-embedding", State: "loaded"}}}
	o.Models = append(o.Models, more...)
	o.JobKey, _ = ecdh.X25519().GenerateKey(rand.Reader)
	_, o.DeviceKey, _ = ed25519.GenerateKey(rand.Reader)
	ctx, cancel := context.WithCancel(context.Background())
	h.t.Cleanup(cancel)
	go func() {
		for ctx.Err() == nil {
			_ = fakenode.Run(ctx, o)
			time.Sleep(10 * time.Millisecond)
		}
	}()
	h.connected(name)
	return k.ID, h.srv.Nodes().JobKey(name).Fingerprint()
}

func (h *creditHub) connected(name string) {
	h.t.Helper()
	for i := 0; h.srv.Nodes().JobKey(name) == nil; i++ {
		if i > 500 {
			h.t.Fatalf("%s never proved its job key", name)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ask puts a device of carol's on the market at price, 0 for the suggested one.
func (h *creditHub) ask(name string, price int64, more ...string) {
	h.t.Helper()
	for _, m := range append([]string{"text", "image"}, more...) {
		if _, err := h.st.UpsertListing(store.Listing{Owner: h.carol, Node: name, Model: m, Price: credits.Micro(price) * credits.Unit, Enabled: true, Visibility: store.VisibilityMarket}); err != nil {
			h.t.Fatal(err)
		}
	}
}

// buyer is a key of bob's, with the most it pays for a request (0: no limit of its own).
func (h *creditHub) buyer(name string, limit int64) string {
	h.t.Helper()
	nk := store.NewKey{Name: name, Kind: store.KindClient, Owner: h.bob, Reach: store.ReachMarket, Shared: true}
	if limit > 0 {
		m := credits.Micro(limit) * credits.Unit
		nk.MaxPrice = &m
	}
	_, secret, err := h.st.CreateKey(h.pep, nk)
	if err != nil {
		h.t.Fatal(err)
	}
	return secret
}

// embed sends n texts as one request of an app and returns the status, the body, and what bob paid. Before run number at
// the hub does then.
func (h *creditHub) embed(base string, n int, at int32, then func()) (status int, body string, paid credits.Micro) {
	h.t.Helper()
	inputs := make([]string, n)
	for i := range inputs {
		inputs[i] = fmt.Sprint("text ", i)
	}
	return h.request(base, "text", inputs, at, then)
}

// pictures sends one picture of each size as one request of an app, as embed does with texts.
func (h *creditHub) pictures(base string, sizes ...int) (status int, body string, paid credits.Micro) {
	h.t.Helper()
	inputs := make([]string, len(sizes))
	for i, n := range sizes {
		inputs[i] = "data:image/png;base64," + base64.StdEncoding.EncodeToString(make([]byte, n))
	}
	return h.request(base, "image", inputs, 0, nil)
}

func (h *creditHub) request(base, model string, inputs []string, at int32, then func()) (status int, body string, paid credits.Micro) {
	h.t.Helper()
	before, err := h.st.Balance(h.bob)
	if err != nil {
		h.t.Fatal(err)
	}
	in, _ := json.Marshal(map[string]any{"model": model, "input": inputs})
	h.lists.Store(0)
	h.sent.Store(0)
	h.models.Store(0)
	h.at, h.then = at, then
	res, body := ask(h.t, "POST", base+"/embeddings", string(in))
	after, err := h.st.Balance(h.bob)
	if err != nil {
		h.t.Fatal(err)
	}
	if at > 0 && h.sent.Load() < at {
		h.t.Errorf("only %d runs", h.sent.Load())
	}
	return res.StatusCode, body, before - after
}

// A batch of an app goes on through what happens to prices and devices in its middle, and costs what the list said.
func TestProxyBatchWithPrices(t *testing.T) {
	const n = 64
	h := newCreditHub(t)
	tv, tvPin := h.device(h.carol, "carol.tv")
	h.ask("carol.tv", 0)
	base, _ := startProxy(t, h.url, h.buyer("app", 0), "-pin", "tv="+tvPin)

	// The owner asks more than a key without a limit pays: this batch still pays the price it was told.
	status, body, paid := h.embed(base, n, n/2, func() { h.ask("carol.tv", 12) })
	if status != 200 || paid != n*10*credits.Unit || h.lists.Load() != 2 { // one of them for the task of the model
		t.Errorf("a raise: %d %.300s, paid %s, %d lists", status, body, paid, h.lists.Load())
	}

	// Nor does a table with a lower suggestion end a batch that was told a price within the one before.
	h.ask("carol.tv", 10)
	status, body, paid = h.embed(base, n, n/2, func() { h.suggest(5) })
	if status != 200 || paid != n*10*credits.Unit || h.lists.Load() != 1 {
		t.Errorf("a lower table: %d %.300s, paid %s, %d lists", status, body, paid, h.lists.Load())
	}
	h.suggest(10)

	// A restarted hub does not know what it told.
	h.ask("carol.tv", 9)
	status, body, paid = h.embed(base, n, n/2, func() {
		old := h.srv
		h.srv = server.New(h.cfg, h.st, server.Build{Version: "t", Commit: "t"})
		t.Cleanup(h.srv.Drain)
		old.Drain()
		h.connected("carol.tv")
	})
	if status != 200 || paid != n*9*credits.Unit || h.lists.Load() != 2 {
		t.Errorf("a restart: %d %.300s, paid %s, %d lists", status, body, paid, h.lists.Load())
	}

	// Of two devices shared in a group the one in use stops being shared. The other one is free; nothing is charged.
	pc, pcPin := h.device(h.carol, "carol.pc")
	h.ask("carol.pc", 0)
	g, err := h.st.CreateGroup(h.carol, "Family")
	if err == nil {
		err = h.st.InviteToGroup(h.carol, g.ID, "bob")
	}
	if err == nil {
		err = h.st.AnswerGroupInvite(h.bob, g.ID, true)
	}
	share := func(id int64, models ...string) {
		if err == nil {
			err = h.st.ShareNode(h.carol, g.ID, id, models)
		}
	}
	share(tv)
	share(pc)
	friend := h.buyer("friend", 0)
	keys, e := (&sealing.Client{Hub: h.url, Key: friend}).Keys(t.Context(), "text")
	if err != nil || e != nil || len(keys) != 2 || !keys[0].Price.Shared || !keys[1].Price.Shared {
		t.Fatalf("shared devices: %v %v %+v", err, e, keys)
	}
	first := map[string]int64{"carol.tv": tv, "carol.pc": pc}[keys[0].Node]
	base, _ = startProxy(t, h.url, friend, "-pin", "tv="+tvPin, "-pin", "pc="+pcPin)
	status, body, paid = h.embed(base, n, n/2, func() { share(first, "image") })
	if err != nil || status != 200 || paid != 0 || h.lists.Load() != 3 {
		t.Errorf("a share ended: %d %.300s %v, paid %s, %d lists", status, body, err, paid, h.lists.Load())
	}
}

// A device above what the key pays is refused with the hub's reason before anything is sent, unless the key allows it. The
// hub is told the size: at the highest price a large request costs the same everywhere.
func TestProxyTooDear(t *testing.T) {
	h := newCreditHub(t)
	_, pin := h.device(h.carol, "carol.tv")
	h.ask("carol.tv", 12)
	base, _ := startProxy(t, h.url, h.buyer("app", 0), "-pin", "tv="+pin)
	if status, body, paid := h.embed(base, 3, 0, nil); status != 402 || !strings.Contains(body, `"code":"max_price_exceeded"`) ||
		!strings.Contains(body, "text costs 12 credits") || paid != 0 || h.sent.Load() != 0 {
		t.Errorf("no limit: %d %s, paid %s, %d runs", status, body, paid, h.sent.Load())
	}
	if status, body, paid := h.pictures(base, 1<<20+1); status != 200 || paid != 100*credits.Unit {
		t.Errorf("a large picture: %d %.300s, paid %s", status, body, paid)
	}
	base, _ = startProxy(t, h.url, h.buyer("rich", 12), "-pin", "tv="+pin)
	if status, body, paid := h.embed(base, 3, 0, nil); status != 200 || paid != 36*credits.Unit {
		t.Errorf("limit 12: %d %s, paid %s", status, body, paid)
	}
}

// A model of the wrong kind, or of none that the hub names, is refused before anything is sent, so it costs nothing.
func TestProxyRefusesTheWrongKind(t *testing.T) {
	h := newCreditHub(t)
	_, pin := h.device(h.carol, "carol.tv", protocol.Model{ID: "labels", Version: "1", Task: "image-classification", State: "loaded"},
		protocol.Model{ID: "odd", Version: "1", State: "loaded"})
	h.ask("carol.tv", 10, "labels", "odd")
	base, _ := startProxy(t, h.url, h.buyer("app", 20), "-pin", "tv="+pin)
	picture := "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("a picture"))
	for range 2 { // also once the right kind has run
		for _, c := range []struct {
			model  string
			inputs []string
			status int
			text   string
		}{
			{"labels", []string{picture}, 400, "nothing was sent: model labels is for image-classification, and input[0] needs a model for image-embedding"},
			{"odd", []string{picture}, 400, "nothing was sent: model odd is for a task the hub does not name"},
			{"gone", []string{picture}, 404, `"code":"model_not_found"`},
			{"image", []string{"a text"}, 400, "nothing was sent: model image is for image-embedding, and input[0] needs a model for text-embedding"},
			{"text", []string{picture}, 400, "nothing was sent: model text is for text-embedding, and input[0] needs a model for image-embedding"},
			{"image", []string{picture, picture, "a text"}, 400, "nothing was sent: input[2] needs a model for text-embedding"},
			{"text", []string{"a text", "another", picture}, 400, "nothing was sent: input[2] needs a model for image-embedding"},
		} {
			if status, body, paid := h.request(base, c.model, c.inputs, 0, nil); status != c.status || !strings.Contains(body, c.text) || paid != 0 || h.sent.Load() != 0 {
				t.Errorf("%s: %d %s, paid %s, %d runs", c.model, status, body, paid, h.sent.Load())
			}
		}
		for _, model := range []string{"labels", "odd", "text", "image"} {
			if res, body := ask(t, "POST", base+"/chat/completions", `{"model":"`+model+`","messages":[]}`); res.StatusCode != 400 ||
				!strings.Contains(body, "a chat needs a model for chat") || h.sent.Load() != 0 {
				t.Errorf("a chat with %s: %d %s, %d runs", model, res.StatusCode, body, h.sent.Load())
			}
		}
		for _, lists := range []int32{2, 1} { // the first request asks for the task, a later one only for the keys
			if status, body, paid := h.request(base, "image", []string{picture}, 0, nil); status != 200 || paid != 10*credits.Unit || h.lists.Load() > lists {
				t.Errorf("the right kind: %d %s, paid %s, %d lists", status, body, paid, h.lists.Load())
			}
			if status, body, paid := h.embed(base, 2, 0, nil); status != 200 || paid != 20*credits.Unit || h.lists.Load() > lists {
				t.Errorf("the right kind: %d %s, paid %s, %d lists", status, body, paid, h.lists.Load())
			}
		}
	}
}

// Another device that offers the same model for something else does not stop the requests to the pinned one.
func TestProxySameModelForAnotherTask(t *testing.T) {
	h := newCreditHub(t)
	offer := func(id, task string) protocol.Model {
		return protocol.Model{ID: id, Version: "1", Task: task, State: "loaded"}
	}
	_, own := h.device(h.bob, "bob.pc", offer("labels", "image-embedding"), fakenode.ChatModel("odd"))
	_, right := h.device(h.carol, "carol.pc", offer("labels", "image-embedding"))
	_, wrong := h.device(h.carol, "carol.tv", offer("labels", "image-classification"), offer("odd", "image-classification"))
	h.ask("carol.pc", 10, "labels")
	h.ask("carol.tv", 10, "labels", "odd")
	key := h.buyer("app", 0)
	picture := "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("a picture"))
	// The hub lists my own device first, as nobody has answered yet, but the pinned one does something else.
	base, _ := startProxy(t, h.url, key, "-pin", "tv="+wrong)
	if status, body, paid := h.request(base, "labels", []string{picture}, 0, nil); status != 400 || !strings.Contains(body, "nothing was sent") || paid != 0 || h.sent.Load() != 0 {
		t.Errorf("only the device for another task: %d %s, paid %s, %d runs", status, body, paid, h.sent.Load())
	}
	for range 3 {
		base, _ := startProxy(t, h.url, key, "-pin", "pc="+own, "-pin", "tv="+wrong)
		if status, body, paid := h.request(base, "labels", []string{picture}, 0, nil); status != 200 || paid != 0 {
			t.Errorf("my own device: %d %s, paid %s", status, body, paid)
		}
		if res, body := ask(t, "POST", base+"/chat/completions", `{"model":"odd","messages":[{"role":"user","content":"hi"}]}`); res.StatusCode != 200 {
			t.Errorf("a chat with my own device: %d %s", res.StatusCode, body)
		}
		base, _ = startProxy(t, h.url, key, "-pin", "pc="+right)
		if status, body, paid := h.request(base, "labels", []string{picture}, 0, nil); status != 200 || paid != 10*credits.Unit {
			t.Errorf("a stranger's device: %d %s, paid %s", status, body, paid)
		}
	}
}

// Every input of a batch goes to a device that is within the limit for all of them, whatever the sizes. Where there is
// none, the answer comes before anything is sent.
func TestProxyBatchOfMixedSizes(t *testing.T) {
	const small, medium, large = 4, 100 << 10, 1<<20 + 1
	largestSmall := credits.SmallMax - sealing.RequestSize("image/png", 0)
	h := newCreditHub(t)
	_, tv := h.device(h.carol, "carol.tv")
	_, pc := h.device(h.carol, "carol.pc")
	for i, tc := range []struct {
		name   string
		tv, pc int64
		limit  int64
		pins   []string
		sizes  []int
		status int
		paid   credits.Micro
		lists  int32
	}{
		{"no limit, tv above the suggestion", 12, 10, 0, []string{tv, pc}, []int{large, small, large, small, medium, small}, 200, 270, 2},
		{"no limit, pc above the suggestion", 10, 12, 0, []string{tv, pc}, []int{large, small, large, small, medium, small}, 200, 270, 2},
		{"no limit, only the dear one is pinned", 12, 12, 0, []string{tv}, []int{large, large, small}, 402, 0, 3},
		{"a limit that only tv keeps for the large one", 4, 10, 70, []string{tv, pc}, []int{small, large, small}, 200, 72, 2},
		{"a limit that no device keeps for the large one", 4, 10, 50, []string{tv, pc}, []int{small, large, small}, 402, 0, 1},
		{"one size class", 12, 10, 0, []string{tv, pc}, []int{small, small + 1, 60 << 10}, 200, 30, 1},
		{"just below the next class", 12, 10, 0, []string{tv, pc}, []int{1<<20 - 200}, 200, 40, 1},
		{"the largest small one, at the limit for it", 12, 10, 10, []string{tv, pc}, []int{largestSmall}, 200, 10, 1},
		{"a byte more", 12, 10, 10, []string{tv, pc}, []int{largestSmall + 1}, 402, 0, 1},
	} {
		key := h.buyer(fmt.Sprint("app", i), tc.limit) // a new one: what it was told before would count
		h.ask("carol.tv", tc.tv)
		h.ask("carol.pc", tc.pc)
		args := []string{}
		for j, p := range tc.pins {
			args = append(args, "-pin", fmt.Sprint("d", j, "=", p))
		}
		base, _ := startProxy(t, h.url, key, args...)
		for try := range 3 {
			lists := tc.lists
			if try == 0 && tc.status == 200 { // the first request also asks for the task of the model
				lists++
			}
			status, body, paid := h.pictures(base, tc.sizes...)
			if status != tc.status || paid != tc.paid*credits.Unit || h.lists.Load() != lists || status != 200 && h.sent.Load() != 0 {
				t.Errorf("%s: %d %.300s, paid %s, %d lists, %d runs", tc.name, status, body, paid, h.lists.Load(), h.sent.Load())
			}
		}
	}
}

// The start without a pin says under each device what its models cost. The -pin lines are those of a hub without prices.
func TestProxyNamesPrices(t *testing.T) {
	h := newCreditHub(t)
	h.device(h.bob, "bob.mac")
	h.device(h.carol, "carol.tv")
	h.ask("carol.tv", 0)
	t.Setenv("AIGW_HUB", h.url)
	t.Setenv("AIGW_KEY", h.buyer("app", 0))
	t.Setenv("AIGW_KEY_FILE", "")
	_, err := aigw(t, "proxy")
	if err == nil {
		t.Fatal("started without a pin")
	}
	_, list, _ := strings.Cut(err.Error(), "those you trust:\n\n")
	list, _, _ = strings.Cut(list, "\n\n")
	blocks := strings.Split(list, "  -pin ")
	if len(blocks) != 3 || blocks[0] != "" || strings.HasPrefix(blocks[1], `"carol`) || strings.HasPrefix(blocks[2], `"carol`) {
		t.Fatalf("want two devices, carol's under another name:\n%s", list)
	}
	for _, b := range blocks[1:] {
		pin, prices, _ := strings.Cut(b+"\n", "\n")
		want := "      image: 10 / 40 / 100 credits (small / medium / large)\n      text: 10 / 40 / 100 credits (small / medium / large)"
		if strings.HasPrefix(pin, `"bob.mac=`) {
			want = "      image: free\n      text: free"
		}
		if strings.TrimRight(prices, "\n") != want {
			t.Errorf("%s:\n%s\nwant\n%s", pin, prices, want)
		}
	}
}

// What a hub says is printed next to lines that are pasted into a shell: only plain names, and only whole prices.
func TestPriceLine(t *testing.T) {
	for _, c := range [][3]string{
		{"m.1_a-B", `{"own":true}`, "      m.1_a-B: free\n"},
		{"m", `{"shared":true}`, "      m: free\n"},
		{"m", `{"credits":{"S":1.25,"M":5,"L":20}}`, "      m: 1.25 / 5 / 20 credits (small / medium / large)\n"},
		{"m", `{"credits":{"S":1}}`, ""},
		{"m", `{}`, ""},
		{"m\n  -pin x", `{"own":true}`, ""},
		{"$(touch x)", `{"own":true}`, ""},
	} {
		var k sealing.KeyEntry
		if err := json.Unmarshal([]byte(`{"price":`+c[1]+`}`), &k); err != nil {
			t.Fatal(err)
		}
		if got := priceLine(c[0], k); got != c[2] {
			t.Errorf("%q %s: %q, want %q", c[0], c[1], got, c[2])
		}
	}
}
