// SPDX-License-Identifier: Apache-2.0

package sealing

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/credits"
)

// priceHub is a hub with credits: it runs a request on a device that costs something only after it told the price, and
// charges what it told.
type priceHub struct {
	t        *testing.T
	mu       sync.Mutex
	devices  []*device
	price    map[string]string // by device: credits for a small request, "" for a device that costs nothing
	told     map[string]string // what the last list said
	lists    []string          // the query of each key list
	runs     []string          // the device of each run that came in
	charged  map[string]int    // by device and price
	spent    credits.Micro     // all of it together
	before   func(run int)     // before run number run is looked at, the hub being locked
	has      string            // what the account has, the answer of GET /v1/credits; "" = the hub has no such route, a code = its refusal
	asked    int               // how often that was asked
	leaveOut bool              // lists leave out a device when what is left does not cover one request of the size asked for
	gather   int               // so many runs must have come in before the first is looked at
	came     chan bool         // closed then
}

func newPriceHub(t *testing.T, devices ...string) (*priceHub, *Client) {
	now := time.Now()
	h := &priceHub{t: t, price: map[string]string{}, charged: map[string]int{}, came: make(chan bool)}
	pins := map[string]string{}
	for _, s := range devices { // "name" or "name=price"
		name, price, _ := strings.Cut(s, "=")
		d := newDevice(name, now)
		h.devices, h.price[name], pins[name] = append(h.devices, d), price, d.bundle.Fingerprint()
	}
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return h, &Client{Hub: ts.URL, Key: "k", Pins: pins}
}

func (h *priceHub) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method == "GET" {
		h.mu.Lock()
		defer h.mu.Unlock()
		if req.URL.Path == "/v1/credits" {
			h.asked++
			switch h.has {
			case "":
				plainly(404, "not_found")(w, nil)
			case "unavailable":
				plainly(503, h.has)(w, nil)
			default:
				_, _ = fmt.Fprintf(w, `{"available":%s,"held":0}`, h.has)
			}
			return
		}
		h.lists, h.told = append(h.lists, req.URL.RawQuery), map[string]string{}
		keys, dear := []map[string]any{}, false
		size, _ := strconv.Atoi(req.URL.Query().Get("bytes"))
		has, err := credits.Parse(h.has)
		for _, d := range h.devices {
			if h.leaveOut && err == nil && h.costs(h.price[d.name], size) > max(has-h.spent, 0) {
				dear = true
				continue
			}
			p := map[string]any{"own": true}
			if c := h.price[d.name]; c != "" {
				p = map[string]any{"credits": map[string]json.Number{"S": json.Number(c), "M": "40", "L": "100"}}
			}
			h.told[d.name] = h.price[d.name]
			keys = append(keys, map[string]any{"node": d.name, "jobKey": d.bundle, "price": p})
		}
		if dear && len(keys) == 0 {
			plainly(402, "insufficient_credits")(w, nil)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": keys})
		return
	}
	env, _ := io.ReadAll(req.Body)
	h.mu.Lock()
	if h.gather--; h.gather == 0 {
		close(h.came)
	}
	wait := h.gather > 0
	h.mu.Unlock()
	if wait {
		<-h.came
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	hd, err := ParseHeader(env)
	if err != nil {
		h.t.Error(err)
		return
	}
	at := slices.IndexFunc(h.devices, func(d *device) bool { return d.bundle.KID == hd.KeyID() })
	name := "gone"
	if at >= 0 {
		name = h.devices[at].name
	}
	h.runs = append(h.runs, name)
	if h.before != nil {
		h.before(len(h.runs))
		at = slices.IndexFunc(h.devices, func(d *device) bool { return d.bundle.KID == hd.KeyID() })
	}
	if at < 0 {
		plainly(409, "job_key_unknown")(w, nil)
		return
	}
	d := h.devices[at]
	if told, ok := h.told[d.name]; h.price[d.name] != "" && (!ok || told == "") {
		plainly(409, "job_key_unknown")(w, nil)
		return
	}
	r, err := OpenRequest(SingleKey{d.job}, Binding{Node: d.name, Model: "m"}, env)
	if err != nil {
		h.t.Error(err)
		return
	}
	if d.answer != nil {
		d.answer(w, r)
		return
	}
	h.charged[d.name+" "+h.told[d.name]]++
	price := h.costs(h.told[d.name], len(env))
	h.spent += price
	out, _ := r.SealResponse("text/plain", append([]byte("did "), r.Body...))
	_ = json.NewEncoder(w).Encode(map[string]any{"sealed": base64.StdEncoding.EncodeToString(out), "charged": price})
}

// costs is the price of a request of size bytes on a device that asks small for a small one.
func (h *priceHub) costs(small string, size int) (price credits.Micro) {
	if small != "" {
		price, _ = credits.Parse(map[credits.SizeClass]string{"S": small, "M": "40", "L": "100"}[credits.ClassOf(size)])
	}
	return price
}

// together runs n inputs of one batch at the same time; each must get its own answer.
func together(t *testing.T, b *Batch, n int) {
	t.Helper()
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			if a, err := b.Run(t.Context(), "text/plain", fmt.Append(nil, i)); err != nil || a.Status != 200 || string(a.Body) != fmt.Sprint("did ", i) {
				t.Errorf("input %d: %+v %v", i, a, err)
			}
		})
	}
	wg.Wait()
}

func batch(t *testing.T, c *Client) *Batch {
	t.Helper()
	b, err := c.Batch(t.Context(), "m", 3)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A hub that was restarted told nobody a price. All inputs are refused at once, one of them fetches the keys, and the
// device they name again with its price runs all of them.
func TestBatchAfterTheHubForgot(t *testing.T) {
	const n = 64
	for _, at := range []int{1, n / 2} {
		h, c := newPriceHub(t, "a=10")
		b := batch(t, c)
		if at == 1 { // every run comes in on the first list
			h.gather = n
		}
		h.before = func(run int) {
			if run == at {
				h.told = nil
			}
		}
		together(t, b, n)
		if len(h.lists) != 2 || h.charged["a 10"] != n || len(h.charged) != 1 {
			t.Errorf("forgot before run %d: %d lists, charged %v", at, len(h.lists), h.charged)
		}
	}
}

// A device stops being free in the middle, and the hub does not name it for a while: the inputs go to the other free
// device, never to the one that costs something.
func TestBatchAfterAShareEnded(t *testing.T) {
	const n = 64
	h, c := newPriceHub(t, "a", "b", "c=10")
	b := batch(t, c)
	h.before = func(run int) {
		if run == n/2 {
			h.devices = h.devices[1:]
		}
	}
	together(t, b, n)
	if len(h.lists) != 2 || h.charged["a "] != n/2-1 || h.charged["b "] != n/2+1 || len(h.charged) != 2 {
		t.Errorf("%d lists, charged %v", len(h.lists), h.charged)
	}
}

// A device that always refuses is asked twice when the new list names it with a price, else once, and by later inputs not
// at all. The refusal is the answer when it is the only one.
func TestBatchGivesUpOnADevice(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		devices    []string
		status     int
		runs       string
		lists      int
	}{
		{"priced", "job_key_unknown", []string{"a=10"}, 409, "a a", 2},
		{"free", "job_key_unknown", []string{"a"}, 409, "a", 2},
		{"priced, and another one", "job_key_unknown", []string{"a=10", "b=10"}, 200, "a a b b b", 2},
		{"free, and another one", "job_key_unknown", []string{"a", "b"}, 200, "a b b b", 2},
		{"cannot open it", "unsupported_media_type", []string{"a=10"}, 415, "a", 1},
		{"cannot open it, and another one", "unsupported_media_type", []string{"a=10", "b=10"}, 200, "a b b b", 1},
	} {
		h, c := newPriceHub(t, tc.devices...)
		h.devices[0].answer = plainly(tc.status, tc.code)
		if tc.status == 200 {
			h.devices[0].answer = plainly(409, tc.code)
		}
		b := batch(t, c)
		for i := range 3 {
			a, err := b.Run(t.Context(), "text/plain", []byte("x"))
			if err != nil || a.Status != tc.status || tc.status != 200 && a.Code() != tc.code {
				t.Errorf("%s, input %d: %+v %v", tc.name, i, a, err)
			}
		}
		if got := strings.Join(h.runs, " "); got != tc.runs || len(h.lists) != tc.lists {
			t.Errorf("%s: runs %s, want %s; %d lists, want %d", tc.name, got, tc.runs, len(h.lists), tc.lists)
		}
	}

	// All inputs at once: each asks the device at most twice, and one of them fetches the keys.
	const n = 64
	h, c := newPriceHub(t, "a=10")
	h.devices[0].answer = plainly(409, "job_key_unknown")
	b := batch(t, c)
	var wg sync.WaitGroup
	h.gather = n
	for range n {
		wg.Go(func() {
			if a, err := b.Run(t.Context(), "text/plain", nil); err != nil || a.Code() != "job_key_unknown" {
				t.Errorf("%+v %v", a, err)
			}
		})
	}
	wg.Wait()
	if len(h.lists) != 2 || len(h.runs) > 2*n {
		t.Errorf("%d lists, %d runs", len(h.lists), len(h.runs))
	}

	// The second try is one for the batch, not one for each input.
	h, c = newPriceHub(t, "a=10")
	b = batch(t, c)
	h.before = func(run int) {
		if run == 1 || run == 3 {
			h.told = nil
		}
	}
	for i, want := range []int{200, 409, 409} {
		if a, err := b.Run(t.Context(), "text/plain", nil); err != nil || a.Status != want {
			t.Errorf("input %d: %+v %v, want %d", i, a, err, want)
		}
	}
	if len(h.runs) != 3 || len(h.lists) != 3 {
		t.Errorf("%d runs, %d lists", len(h.runs), len(h.lists))
	}

}

// A batch with bodies of two size classes uses only devices that are named for both, with the keys of the newer list; the
// same again after a restart of the hub. Devices that cost nothing are the same for every size.
func TestBatchOfMixedSizes(t *testing.T) {
	h, c := newPriceHub(t, "a=10", "b=10", "c=10")
	a, b, d := h.devices[0], h.devices[1], h.devices[2]
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" && r.URL.Path != "/v1/credits" {
			h.mu.Lock()
			b.rotate(time.Now())
			h.devices = []*device{a, b}
			if r.URL.Query().Get("bytes") == "117" {
				h.devices = []*device{d, b}
			}
			h.mu.Unlock()
		}
		h.ServeHTTP(w, r)
	}))
	defer front.Close()
	c.Hub = front.URL
	mixed, err := c.Batch(t.Context(), "m", 2<<20, 117, 70_000)
	if err != nil {
		t.Fatal(err)
	}
	h.before = func(run int) {
		if run == 5 {
			h.told = nil
		}
	}
	together(t, mixed, 20)
	both := "model=m&bytes=2097152 model=m&bytes=117"
	if got := strings.Join(h.lists, " "); got != both+" "+both || h.charged["b 10"] != 20 || len(h.charged) != 1 {
		t.Errorf("lists %s, charged %v", got, h.charged)
	}

	h, c = newPriceHub(t, "a")
	if _, err := c.Batch(t.Context(), "m", 2<<20, 3); err != nil || len(h.lists) != 1 {
		t.Errorf("free: %d lists, %v", len(h.lists), err)
	}
}

// A batch that costs more than the account has does not start. Devices on which it can be paid to its end run all of it,
// also when the list is fetched again in the middle; a hub that does not say what the account has is used as before.
func TestBatchThatCannotBePaid(t *testing.T) {
	small, medium := 200, 70_000
	for _, tc := range []struct {
		name    string
		has     string
		devices []string
		sizes   []int
		code    string // of the refusal, "" = it runs
		charged string
		asked   int
	}{
		{"one input too many", "29.999999", []string{"a=10"}, []int{small, small, small}, "insufficient_credits", "map[]", 1},
		{"just enough", "30", []string{"a=10"}, []int{small, small, small}, "", "map[a 10:3]", 1},
		{"sizes count", "49", []string{"a=10"}, []int{small, medium}, "insufficient_credits", "map[]", 1},
		{"sizes count, just enough", "50", []string{"a=10"}, []int{small, medium}, "", "map[a 10:2]", 1},
		{"a cheaper one can be paid", "15", []string{"a=10", "b=5"}, []int{small, small, small}, "", "map[b 5:3]", 1},
		{"a free one", "0", []string{"a=10", "b"}, []int{small, small, small}, "", "map[b :3]", 1},
		{"a free one, in debt", "-3", []string{"a=10", "b"}, []int{small, small, small}, "", "map[b :3]", 1},
		{"only free ones", "0", []string{"b"}, []int{small, small, small}, "", "map[b :3]", 0},
		{"one input: the hub's own check", "0", []string{"a=10"}, []int{small}, "", "map[a 10:1]", 0},
		{"the hub does not say", "", []string{"a=10"}, []int{small, small, small}, "", "map[a 10:3]", 1},
		{"the hub cannot say now", "unavailable", []string{"a=10"}, []int{small, small, small}, "unavailable", "map[]", 1},
	} {
		h, c := newPriceHub(t, tc.devices...)
		h.has = tc.has
		h.before = func(run int) {
			if run == 2 { // the hub was restarted: the list is fetched again
				h.told = nil
			}
		}
		b, err := c.Batch(t.Context(), "m", tc.sizes...)
		var refused *KeysError
		if tc.code != "" {
			if !errors.As(err, &refused) || !strings.Contains(string(refused.Body), `"`+tc.code+`"`) || len(h.runs) > 0 {
				t.Errorf("%s: %v, runs %v", tc.name, err, h.runs)
			} else if tc.code == "insufficient_credits" && (refused.Status != 402 || !strings.Contains(string(refused.Body), tc.has+" available")) {
				t.Errorf("%s: %d %s", tc.name, refused.Status, refused.Body)
			}
		} else if err != nil {
			t.Errorf("%s: %v", tc.name, err)
		} else {
			for i, size := range tc.sizes {
				if a, err := b.Run(t.Context(), "text/plain", make([]byte, size-RequestSize("text/plain", 0))); err != nil || a.Status != 200 {
					t.Errorf("%s, input %d: %+v %v", tc.name, i, a, err)
				}
			}
		}
		if got := fmt.Sprint(h.charged); got != tc.charged || h.asked != tc.asked {
			t.Errorf("%s: charged %s, want %s; asked %d times, want %d", tc.name, got, tc.charged, h.asked, tc.asked)
		}
	}
}

// Each list is judged at its own prices and for the inputs that are left, also one that is fetched in the middle: a device
// that was not there before, a price that rose, a device that is no longer free. What cannot be paid to the end ends the
// batch before it costs more.
func TestBatchLooksAtEachListAnew(t *testing.T) {
	for _, tc := range []struct {
		name    string
		has     string
		devices []string
		change  func(h *priceHub) // before the second input
		ok      int               // so many of the 3 inputs get an answer
		charged string
		asked   int
	}{
		{"a new device, too dear", "24.999999", []string{"z=10", "a=5"}, func(h *priceHub) { h.devices = h.devices[:1] }, 1, "map[a 5:1]", 1},
		{"a new device", "25", []string{"z=10", "a=5"}, func(h *priceHub) { h.devices = h.devices[:1] }, 3, "map[a 5:1 z 10:2]", 1},
		{"a higher price, too dear", "24.999999", []string{"a=5"}, func(h *priceHub) { h.price["a"], h.told = "10", nil }, 1, "map[a 5:1]", 1},
		{"a higher price", "25", []string{"a=5"}, func(h *priceHub) { h.price["a"], h.told = "10", nil }, 3, "map[a 10:2 a 5:1]", 1},
		{"no longer free, too dear", "19.999999", []string{"a"}, func(h *priceHub) { h.price["a"], h.told = "10", nil }, 1, "map[a :1]", 1},
		{"no longer free", "20", []string{"a"}, func(h *priceHub) { h.price["a"], h.told = "10", nil }, 3, "map[a :1 a 10:2]", 1},
		{"the free one goes away", "19.999999", []string{"z=10", "a"}, func(h *priceHub) { h.devices = h.devices[:1] }, 1, "map[a :1]", 1},
		{"the free one goes away, another one comes", "19.999999", []string{"z=10", "b", "a"}, func(h *priceHub) { h.devices = h.devices[:2] }, 3, "map[a :1 b :2]", 1},
	} {
		h, c := newPriceHub(t, tc.devices...)
		h.has = tc.has
		all := h.devices
		h.devices = all[len(all)-1:] // the first list names the last device only
		b, err := c.Batch(t.Context(), "m", 200, 200, 200)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		h.before = func(run int) {
			if run == 2 {
				h.devices = all
				tc.change(h)
			}
		}
		ok := 0
		for i := range 5 { // a caller that goes on after the refusal pays nothing either
			a, err := b.Run(t.Context(), "text/plain", []byte("x"))
			var refused *KeysError
			if err == nil && a.Status == 200 {
				if ok++; ok == 3 {
					break
				}
			} else if !errors.As(err, &refused) || refused.Status != 402 || !strings.Contains(string(refused.Body), "2 requests to m cost 20 credits together") {
				t.Errorf("%s, input %d: %+v %v", tc.name, i, a, err)
			}
		}
		if got := fmt.Sprint(h.charged); ok != tc.ok || got != tc.charged || h.asked != tc.asked {
			t.Errorf("%s: %d answers, want %d; charged %s, want %s; asked %d times, want %d", tc.name, ok, tc.ok, got, tc.charged, h.asked, tc.asked)
		}
	}
}

// The balance covers the batch exactly and the hub is restarted in the middle: inputs that are on their way count once.
func TestBatchPaidExactlyAtOnce(t *testing.T) {
	const n = 64
	h, c := newPriceHub(t, "a=10")
	h.has = "640"
	sizes := slices.Repeat([]int{200}, n)
	b, err := c.Batch(t.Context(), "m", sizes...)
	if err != nil {
		t.Fatal(err)
	}
	h.before = func(run int) {
		if run == n/2 {
			h.told = nil
		}
	}
	together(t, b, n)
	if h.spent != 640*credits.Unit {
		t.Errorf("%s spent", h.spent)
	}
}

// A device stops being free while inputs are on their way: the balance is read beside the inputs that end meanwhile.
func TestBatchPriceComesWhileOthersEnd(t *testing.T) {
	const n = 16
	for range 20 {
		h, c := newPriceHub(t, "a")
		h.has = "1000"
		b, err := c.Batch(t.Context(), "m", slices.Repeat([]int{200}, n)...)
		if err != nil {
			t.Fatal(err)
		}
		h.before = func(run int) {
			if run == n/2 {
				h.price["a"], h.told = "10", nil
			}
		}
		together(t, b, n)
		if h.asked != 1 {
			t.Errorf("asked %d times for the balance", h.asked)
		}
	}
}

// A list that was fetched while the larger input was on its way is for the smaller ones only. When the larger one comes back
// refused, it goes by a list of its own size.
func TestBatchInputComesBackToAListForOthers(t *testing.T) {
	h, c := newPriceHub(t, "b=5", "a=10")
	both, onWay, refuse := h.devices, make(chan bool), make(chan bool)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" { // b costs more than this key pays for a medium one
			h.mu.Lock()
			if h.devices = both; r.URL.Query().Get("bytes") == "70000" {
				h.devices = both[1:]
			}
			h.mu.Unlock()
		} else if r.ContentLength > credits.SmallMax && onWay != nil {
			_, _ = io.Copy(io.Discard, r.Body)
			onWay <- true
			<-refuse
			onWay = nil
			plainly(409, "job_key_unknown")(w, nil)
			return
		}
		h.ServeHTTP(w, r)
	}))
	defer front.Close()
	c.Hub = front.URL
	b, err := c.Batch(t.Context(), "m", 200, 70_000)
	if err != nil {
		t.Fatal(err)
	}
	run := func(size int) {
		if a, err := b.Run(t.Context(), "text/plain", make([]byte, size-RequestSize("text/plain", 0))); err != nil || a.Status != 200 {
			t.Errorf("%d bytes: %+v %v", size, a, err)
		}
	}
	var wg sync.WaitGroup
	wg.Go(func() { run(70_000) })
	<-onWay
	h.told = nil
	run(200)
	close(refuse)
	wg.Wait()
	if got := strings.Join(h.lists, " "); got != "model=m&bytes=70000 model=m&bytes=200 model=m&bytes=200 model=m&bytes=70000" || fmt.Sprint(h.runs) != "[a b a]" {
		t.Errorf("lists %s, runs %v", got, h.runs)
	}
}

// A new price that the batch could not hold against the balance, because the hub did not say the balance just then, is not
// paid by the next input either: it looks first.
func TestBatchLooksAgainAfterAFailedLook(t *testing.T) {
	h, c := newPriceHub(t, "a")
	b, err := c.Batch(t.Context(), "m", 200, 200, 200)
	if err != nil {
		t.Fatal(err)
	}
	h.has, h.price["a"], h.told = "unavailable", "10", nil
	for i, want := range []int{503, 503, 402, 402} {
		if i == 2 {
			h.has = "29"
		}
		var refused *KeysError
		if a, err := b.Run(t.Context(), "text/plain", []byte("x")); !errors.As(err, &refused) || refused.Status != want {
			t.Errorf("input %d: %+v %v, want %d", i, a, err, want)
		}
	}
	if len(h.charged) > 0 || len(h.runs) != 1 {
		t.Errorf("charged %v, runs %v", h.charged, h.runs)
	}
}

// Whatever devices and prices come and go between the inputs: a batch never costs more than the account had, and it ends
// early only when no device could do the rest for what was left.
func TestBatchNeverOutrunsTheBalance(t *testing.T) {
	ended := 0
	for seed := range uint64(400) {
		r := rand.New(rand.NewPCG(seed, 1))
		h, c := newPriceHub(t, "a", "b", "c")
		h.leaveOut = true
		all := h.devices
		shuffle := func() {
			h.devices, h.told = nil, nil
			for _, d := range all {
				if h.price[d.name] = ""; r.IntN(8) > 0 {
					h.price[d.name] = fmt.Sprint(1 + r.IntN(20))
				}
				if r.IntN(2) == 0 {
					h.devices = append(h.devices, d)
				}
			}
		}
		for len(h.devices) == 3 || len(h.devices) == 0 {
			shuffle()
		}
		has := credits.Micro(r.IntN(120)) * credits.Unit
		h.has = has.String()
		sizes := make([]int, 2+r.IntN(6))
		for i := range sizes {
			sizes[i] = []int{200, 200, 70_000}[r.IntN(3)]
		}
		h.before = func(int) {
			if r.IntN(4) == 0 {
				shuffle()
			}
		}
		b, err := c.Batch(t.Context(), "m", sizes...)
		left := sizes
		for err == nil && len(left) > 0 {
			var a *Answer
			if a, err = b.Run(t.Context(), "text/plain", make([]byte, left[0]-RequestSize("text/plain", 0))); err == nil && a.Status != 200 {
				break // the devices went away
			} else if err == nil {
				left = left[1:]
			}
		}
		if h.spent > has {
			t.Errorf("seed %d: %s spent of %s", seed, h.spent, has)
		}
		var refused *KeysError
		if !errors.As(err, &refused) {
			continue
		}
		ended++
		for _, d := range h.devices {
			var rest credits.Micro
			for _, n := range left {
				p, _ := credits.Parse(h.price[d.name])
				if h.price[d.name] != "" && n > 200 {
					p = 40 * credits.Unit
				}
				rest += p
			}
			if rest <= has-h.spent {
				t.Errorf("seed %d: ended with %s of %s spent, the rest costs %s on %s", seed, h.spent, has, rest, d.name)
			}
		}
	}
	if ended < 50 {
		t.Errorf("only %d batches ended for the balance", ended)
	}
}

// A pinned device that is left out because the balance does not cover the batch does not open the way to a device the client
// has never seen, not with trust on first use either.
func TestBatchThatCannotBePaidKeepsToThePins(t *testing.T) {
	h, c := newPriceHub(t, "a=10", "b=5", "new")
	h.has, c.TrustOnFirstUse = "15", true
	delete(c.Pins, "b")
	delete(c.Pins, "new")
	_, err := c.Batch(t.Context(), "m", 200, 200, 200)
	var refused *KeysError
	if !errors.As(err, &refused) || refused.Status != 402 || !strings.Contains(string(refused.Body), "cost 30 credits together") || len(c.Pins) != 1 {
		t.Errorf("%v, pins %v", err, c.Pins)
	}
	// without any pin the first one that can be paid is trusted
	clear(c.Pins)
	b, err := c.Batch(t.Context(), "m", 200, 200, 200)
	if err != nil {
		t.Fatal(err)
	}
	if a, err := b.Run(t.Context(), "text/plain", []byte("x")); err != nil || a.Status != 200 || fmt.Sprint(h.runs) != "[b]" || c.Pins["b"] == "" {
		t.Errorf("%+v %v, runs %v, pins %v", a, err, h.runs, c.Pins)
	}
}

// RunKeys is as it was: each run starts with the list it is given, fetches the keys again once, and asks no device twice.
func TestRunKeys(t *testing.T) {
	for _, tc := range []struct {
		name   string
		rotate int // so many lists name a key of a's that is gone by the time of the run
		price  string
		runs   string
		status int
	}{
		{"restarted once", 1, "", "gone a", 200},
		{"always a new key", 5, "", "gone gone", 409},
		{"a price that was not told", 0, "=10", "a", 409},
	} {
		h, c := newPriceHub(t, "a"+tc.price)
		front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h.ServeHTTP(w, r)
			if r.Method == "GET" && len(h.lists) <= tc.rotate {
				h.devices[0].rotate(time.Now())
			}
		}))
		c.Hub = front.URL
		keys, err := c.Keys(t.Context(), "m")
		if err != nil {
			t.Fatal(err)
		}
		h.told = nil
		a, err := c.RunKeys(t.Context(), keys, "m", "text/plain", nil)
		if got := strings.Join(h.runs, " "); err != nil || a.Status != tc.status || got != tc.runs || len(h.lists) != 2 {
			t.Errorf("%s: %+v %v, runs %s, %d lists", tc.name, a, err, got, len(h.lists))
		}
		front.Close()
	}
}

// Too dear is final, for a run and for the new list; the reason is the hub's. The next input asks anew.
func TestBatchTooDear(t *testing.T) {
	h, c := newPriceHub(t, "a=10")
	h.devices[0].answer = plainly(402, "max_price_exceeded")
	b := batch(t, c)
	if a, err := b.Run(t.Context(), "text/plain", nil); err != nil || a.Code() != "max_price_exceeded" || len(h.runs) != 1 || len(h.lists) != 1 {
		t.Errorf("run: %+v %v, runs %v", a, err, h.runs)
	}

	refuse := true
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" && refuse {
			plainly(402, "max_price_exceeded")(w, nil)
			return
		}
		h.ServeHTTP(w, r)
	}))
	defer front.Close()
	h.devices[0].answer, h.told, c.Hub = nil, nil, front.URL
	var ke *KeysError
	if _, err := b.Run(t.Context(), "text/plain", nil); !errors.As(err, &ke) || ke.Status != 402 || !strings.Contains(string(ke.Body), "max_price_exceeded") {
		t.Errorf("list: %v", err)
	}
	refuse = false
	if a, err := b.Run(t.Context(), "text/plain", nil); err != nil || a.Status != 200 {
		t.Errorf("the next input: %+v %v", a, err)
	}
}

// A run that waits for another one's list ends with its own context.
func TestBatchWaitsNoLongerThanItsContext(t *testing.T) {
	h, c := newPriceHub(t, "a=10")
	b := batch(t, c)
	h.told = nil
	asked, goOn := make(chan bool), make(chan bool)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			asked <- true
			<-goOn
		}
		h.ServeHTTP(w, r)
	}))
	defer front.Close()
	c.Hub = front.URL
	first := make(chan error, 1)
	go func() { _, err := b.Run(t.Context(), "text/plain", nil); first <- err }()
	<-asked
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := b.Run(ctx, "text/plain", nil); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrOutcomeUnknown) {
		t.Errorf("waiting: %v", err)
	}
	close(goOn)
	if err := <-first; err != nil {
		t.Errorf("the run that fetched the list: %v", err)
	}
}

// The hub is told the size of the largest envelope, in every list of a batch; without a size the question is the old one.
func TestKeysForASize(t *testing.T) {
	h, c := newPriceHub(t, "a=10", "b")
	keys, err := c.Keys(t.Context(), "m")
	if err != nil || len(keys) != 2 || keys[0].Price.Own || fmt.Sprint(keys[0].Price.Credits) != "map[L:100 M:40 S:10]" || !keys[1].Price.Own || keys[1].Price.Credits != nil {
		t.Fatalf("%+v %v", keys, err)
	}
	_, _ = c.RunKeys(t.Context(), keys, "m", "text/plain", []byte("12345"))
	_, _ = c.Run(t.Context(), "m", "text/plain", []byte("12345"))
	_, _ = c.Run(t.Context(), "m", "text/plain", nil)
	b, _ := c.Batch(t.Context(), "m", 1000)
	h.told = nil
	_, _ = b.Run(t.Context(), "text/plain", []byte("1"))
	if got := strings.Join(h.lists, " "); got != "model=m model=m&bytes=119 model=m&bytes=114 model=m&bytes=1000 model=m&bytes=1000" {
		t.Error(got)
	}
	pub, _ := keys[0].JobKey.PublicKey()
	for _, ct := range []string{"a", "text/plain; charset=utf-8", strings.Repeat("x", 255)} {
		env, _, err := SealRequest(pub, Binding{Node: "a", Model: "m"}, ct, []byte("12345"), time.Now())
		if err != nil || len(env) != RequestSize(ct, 5) {
			t.Errorf("%d bytes, not %d: %v", len(env), RequestSize(ct, 5), err)
		}
	}
}
