// SPDX-License-Identifier: Apache-2.0

package server

import (
	"fmt"
	"net/http"
	"slices"
	"strings"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/nodes"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/sealing"
)

// The page /account/try: a signed-in person uses their own devices from the browser, which seals each request
// (web/static/sealed.js, docs/E2E.md). No key goes to the browser: the two routes below answer what /v1/sealing/keys and
// /v1/models/{id}/run answer to a key that may use its owner's devices only, so nothing here can spend credits. The person can
// switch that on for the page: with others=1 the routes answer like to a key that may use other accounts' devices, both those on
// the market and those that a trusted group shares, which are free.

// asksOthers reports whether r, sent by p, asks for other people's devices too, which it may for a model the page has a form for.
func (a *accounts) asksOthers(r *http.Request, p auth.Principal) bool {
	q := r.URL.Query()
	id := q.Get("model")
	return q.Get("others") == "1" && slices.ContainsFunc(a.s.visibleOffers(otherDevices(&p), id, a.s.nodes.Candidates(id)), formForOthers)
}

// formForOthers reports whether o is somebody else's and has a form. It goes by what the device of o itself reports: another one
// may have a model of the same id for another task.
func formForOthers(o offer) bool {
	return o.tier > tierOwn && answerKind(o.modelInfo.Task) != kindOther
}

// otherDevices makes p, which reaches its own devices, reach those that groups share with it and those on the market too, the
// cheapest first.
func otherDevices(p *auth.Principal) *auth.Principal {
	p.Reach, p.Shared, p.Routing = store.ReachMarket, true, store.RoutingCheapest
	return p
}

// ownDevices makes p reach what an ordinary key reaches with every switch off.
func ownDevices(p *auth.Principal) *auth.Principal {
	p.Reach, p.Shared, p.Local = store.ReachOwn, false, false
	return p
}

// tryAs admits a request of u under its account's limits, as the API does for a key (native.go). done ends it; nil: refused,
// and the answer is written.
func (a *accounts) tryAs(w http.ResponseWriter, r *http.Request, u store.User) (p *auth.Principal, done func()) {
	k, err := a.s.st.BrowserKey(u.Owner, u.Handle)
	if err == nil {
		p = a.s.auth.PrincipalOfKey(k)
	}
	if p == nil {
		apierr.Write(w, apierr.Unavailable, "could not read your account; try again")
		return nil, nil
	}
	info(r).principal = ownDevices(p)
	if a.asksOthers(r, *p) {
		otherDevices(p)
	}
	d := a.s.auth.Admit(p)
	if d == nil {
		done, d = a.s.auth.Enter(p)
	}
	if d != nil {
		a.s.capReached(p, d)
		apierr.RetryAfter(w, d.RetryAfter)
		apierr.Write(w, d.Code, d.Message)
		return nil, nil
	}
	return p, done
}

// tryKeys is GET /account/api/try/keys?model=<id>[&bytes=<n>][&others=1]. With others=1 X-Credits-Available is what the account
// can spend: two pictures are two requests, and the page asks for neither when there is not enough for both.
func (a *accounts) tryKeys(w http.ResponseWriter, r *http.Request, u store.User) {
	p, done := a.tryAs(w, r, u)
	if p == nil {
		return
	}
	defer done()
	if p.Reach == store.ReachMarket {
		have, err := a.s.st.Balance(u.Owner)
		if err != nil {
			apierr.Write(w, apierr.Unavailable, "could not read your credits; try again")
			return
		}
		w.Header().Set("X-Credits-Available", have.String())
	}
	a.s.sealingKeysAPI(w, r, p)
}

// tryRun is POST /account/api/try/run?model=<id>[&others=1] with a sealed body; X-Max-Price is the price the person saw.
func (a *accounts) tryRun(w http.ResponseWriter, r *http.Request, u store.User) {
	if !sealing.IsContentType(r.Header.Get("Content-Type")) {
		apierr.Write(w, apierr.UnsupportedMediaType, "the body must be sealed: "+sealing.ContentType)
		return
	}
	if msg := parseBuyerHeaders(r, info(r)); msg != "" {
		apierr.Write(w, apierr.BadRequest, msg)
		return
	}
	p, done := a.tryAs(w, r, u)
	if p == nil {
		return
	}
	defer done()
	id := r.URL.Query().Get("model")
	if !a.s.nodes.Has(id) || !a.s.visibleTo(p, id) { // a model on other people's devices looks like none
		apierr.Write(w, apierr.ModelNotFound, noModel(id))
		return
	}
	a.s.runModel(w, r, p, id, false)
}

// tryModel is a model that one of the person's devices can answer now.
type tryModel struct {
	ID, Task string
	Kind     string // the form it gets on the page: labels, embedding (two pictures compared), chat or kindOther (none)
	Devices  []string
}

const kindOther = "other"

// otherModel is a model that other people's devices answer now and none of the person's own. It is free when a trusted group
// shares one of them; else Small and Medium are the credits that the cheapest asks for a request of that size. The page makes no
// picture that is larger.
type otherModel struct {
	ID, Kind      string
	Free          bool
	Small, Medium credits.Micro
}

// least is the least that its form costs: "How alike are two pictures?" sends two requests.
func (m otherModel) least() credits.Micro {
	if m.Kind == "embedding" {
		return 2 * m.Small
	}
	return m.Small
}

// quietDevice is a device of the person that cannot answer now, or not with all its models.
type quietDevice struct {
	Name   string
	State  string   // off, old (see Old) or empty (ready, but it offers no model: it has none, or none that runs); "" for one that waits
	Old    []string // models that it cannot open sealed requests for
	Wait   *waiting
	Models []string // of one that waits
}

func (a *accounts) tryPage(w http.ResponseWriter, r *http.Request, sess store.AccountSession, u store.User) {
	models, old := a.tryModels(r, u)
	quiet, err := a.quietDevices(u, models, old)
	if err != nil {
		a.unreadable(w, r, sess, u, err)
		return
	}
	data := map[string]any{"Title": "Try it", "CSRF": sess.CSRF, "User": u, "Prefix": keyPrefix(u), "Models": models, "Quiet": quiet, "Market": a.s.creditsMode()}
	if others := a.modelsOfOthers(r, u, models); others != nil {
		data["Others"] = others
		var from credits.Micro
		for _, m := range others {
			if m.Free {
				data["Free"] = true
			} else if from == 0 || m.least() < from {
				from = m.least()
			}
		}
		data["From"] = from
	}
	a.render(w, r, "try", data, http.StatusOK)
}

// tryModels lists what tryKeys would name a device for; old: by device, the models it has but takes no sealed requests for.
func (a *accounts) tryModels(r *http.Request, u store.User) (out []tryModel, old map[string][]string) {
	ri := &reqInfo{ip: info(r).ip, principal: ownDevices(&auth.Principal{Kind: store.KindClient, Owner: u.Owner})}
	old = map[string][]string{}
	for _, e := range a.s.nodes.Catalog() {
		os := a.s.sealingOffers(ri, e.Model.ID)
		m := tryModel{ID: e.Model.ID}
		for i, jk := range a.s.offerJobKeys(r.Context(), os) {
			name := shortName(u, os[i].node)
			if jk == nil {
				old[name] = append(old[name], e.Model.ID)
				continue
			}
			m.Task = os[i].modelInfo.Task
			m.Devices = append(m.Devices, name)
		}
		if m.Devices != nil {
			m.Kind = answerKind(m.Task)
			out = append(out, m)
		}
	}
	return out, old
}

// modelsOfOthers are the models for the forms of the page that other people's devices answer now and none of own can.
func (a *accounts) modelsOfOthers(r *http.Request, u store.User, own []tryModel) (out []otherModel) {
	ri := &reqInfo{ip: info(r).ip, principal: otherDevices(ownDevices(&auth.Principal{Kind: store.KindClient, Owner: u.Owner}))}
	refuse := a.s.refuseSealedChat()
	for _, e := range a.s.nodes.Catalog() {
		id := e.Model.ID
		if slices.ContainsFunc(own, func(m tryModel) bool { return m.ID == id }) {
			continue
		}
		os := a.s.sealingOffers(ri, id)
		if i := slices.IndexFunc(os, func(o offer) bool { return formForOthers(o) && a.s.takesSealed(o, refuse) }); i >= 0 {
			out = append(out, otherModel{id, answerKind(os[i].modelInfo.Task), os[i].shared, os[i].prices[credits.SizeS], os[i].prices[credits.SizeM]})
		}
	}
	return out
}

func answerKind(task string) string {
	switch {
	case task == protocol.TaskChat:
		return "chat"
	case task == "image-classification":
		return "labels"
	case task == "image-embedding":
		return "embedding"
	}
	return kindOther
}

func (a *accounts) quietDevices(u store.User, models []tryModel, old map[string][]string) ([]quietDevice, error) {
	keys, err := a.s.st.OwnerKeys(u.Owner, false)
	if err != nil {
		return nil, err
	}
	online := map[int64]nodes.Info{}
	for _, n := range a.s.nodes.Snapshot() {
		if n.Online {
			online[n.KeyID] = n
		}
	}
	var out []quietDevice
	for _, k := range keys {
		name := shortName(u, k.Name)
		d := quietDevice{Name: name, State: "off", Old: old[name]}
		if k.Kind != store.KindNode || d.Old == nil && slices.ContainsFunc(models, func(m tryModel) bool { return slices.Contains(m.Devices, name) }) {
			continue
		}
		if n, ok := online[k.ID]; ok {
			if d.Wait = waitingFor(n.Protections); d.Wait != nil {
				d.State = ""
				for _, m := range n.Models {
					d.Models = append(d.Models, m.ID)
				}
			} else if d.Old != nil {
				d.State = "old"
			} else {
				d.State = "empty"
			}
		}
		out = append(out, d)
	}
	slices.SortFunc(out, func(x, y quietDevice) int {
		switch { // those that are off last
		case x.State == "off" && y.State != "off":
			return 1
		case y.State == "off" && x.State != "off":
			return -1
		}
		return strings.Compare(x.Name, y.Name)
	})
	return out, nil
}

// waits are the reasons for not serving that the app and the node give (OwnerProtections.java, guest.go, node.go), and what
// the account pages say of each: the badge, and how the sentence "Waiting until ..." goes on.
var waits = []struct {
	state, badge, until string
	minutes             bool // for as long as the device's rules ask for
	words               []string
}{
	{"battery", "on battery", "it is plugged in", false, []string{"on battery"}},
	{"screen", "screen on, or just switched off", "its screen is off", true, []string{"screen o"}}, // on, or off for less than its minutes
	{"in-use", "in use, or just used", "nobody uses this computer", true, []string{"user active", "stay idle"}},
	{"busy", "busy with other programs", "other programs leave it idle", true, []string{"CPU busy"}},
	{"warm", "too warm", "it has cooled down", false, []string{"device is warm", "hot ("}},
	{"metered", "on mobile data", "it is on Wi-Fi without a data limit", false, []string{"metered data"}},
	{"starting", "starting", "it has started", false, []string{"starting", "checking the device"}},
}

// waiting says why a connected device does not serve now.
type waiting struct {
	States, Badges []string // see waits; paused: for a reason that is not among them
	For            string   // goes on after "waiting": " until it is plugged in"
}

// waitingFor is nil for a device that serves, or that does not say.
func waitingFor(p *protocol.Protections) *waiting {
	if p == nil || p.Serving {
		return nil
	}
	w := &waiting{}
	var until []string
	for _, x := range waits {
		if !slices.ContainsFunc(x.words, func(s string) bool { return strings.Contains(p.Reason, s) }) {
			continue
		}
		u := x.until
		switch {
		case !x.minutes || p.IdleMinutes <= 0:
		case p.IdleMinutes == 1:
			u += " for 1 minute"
		default:
			u += fmt.Sprintf(" for %g minutes", p.IdleMinutes)
		}
		w.States, w.Badges, until = append(w.States, x.state), append(w.Badges, x.badge), append(until, u)
	}
	switch {
	case until != nil:
		w.For = " until " + strings.Join(until, " and ")
	case p.Reason != "":
		w.For = " (" + p.Reason + ")"
	}
	if until == nil {
		w.States, w.Badges = []string{"paused"}, []string{"paused"}
	}
	return w
}
