// SPDX-License-Identifier: Apache-2.0

package server

import (
	"cmp"
	"net/http"
	"slices"
	"strings"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/nodes"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/sealing"
)

// The page /account/try: a signed-in person uses their own devices from the browser, which seals each request
// (web/static/sealed.js, docs/E2E.md). No key goes to the browser: the two routes below answer what /v1/sealing/keys and
// /v1/models/{id}/run answer to a key that may use its owner's devices only, so nothing here can spend credits.

// ownDevices makes p reach what an ordinary key reaches with every switch off.
func ownDevices(p *auth.Principal) *auth.Principal {
	p.Reach, p.Shared, p.Local = store.ReachOwn, false, false
	return p
}

// tryAs admits a request of u under its account's limits, as the API does for a key (native.go). done ends it; nil: refused,
// and the answer is written.
func (a *accounts) tryAs(w http.ResponseWriter, r *http.Request, u store.User) (p *auth.Principal, done func()) {
	id, err := a.s.st.BrowserKey(u.Owner, u.Handle)
	if err == nil {
		p = a.s.auth.PrincipalOf(id)
	}
	if p == nil {
		apierr.Write(w, apierr.Unavailable, "could not read your account; try again")
		return nil, nil
	}
	info(r).principal = ownDevices(p)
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

// tryKeys is GET /account/api/try/keys?model=<id>[&bytes=<n>].
func (a *accounts) tryKeys(w http.ResponseWriter, r *http.Request, u store.User) {
	if p, done := a.tryAs(w, r, u); p != nil {
		defer done()
		a.s.sealingKeysAPI(w, r, p)
	}
}

// tryRun is POST /account/api/try/run?model=<id> with a sealed body.
func (a *accounts) tryRun(w http.ResponseWriter, r *http.Request, u store.User) {
	if !sealing.IsContentType(r.Header.Get("Content-Type")) {
		apierr.Write(w, apierr.UnsupportedMediaType, "the body must be sealed: "+sealing.ContentType)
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
	Kind     string // the form it gets on the page: labels, embedding (two pictures compared), chat or other (none)
	Devices  []string
}

// quietDevice is a device of the person that answers none of the models on the page now.
type quietDevice struct {
	Name   string
	States []string // off, empty (ready, but without a model for the page), or what it waits for: see waitStates
	Idle   float64  // the minutes without use that its rules ask for
	Reason string   // the device's own words, "" when it gives none
}

func (a *accounts) tryPage(w http.ResponseWriter, r *http.Request, sess store.AccountSession, u store.User) {
	models := a.tryModels(r, u)
	quiet, err := a.quietDevices(u, models)
	if err != nil {
		a.unreadable(w, r, sess, u, err)
		return
	}
	a.render(w, r, "try", map[string]any{"Title": "Try it", "CSRF": sess.CSRF, "User": u, "Prefix": keyPrefix(u),
		"Models": models, "Quiet": quiet}, http.StatusOK)
}

// tryModels lists what tryKeys would name a device for.
func (a *accounts) tryModels(r *http.Request, u store.User) []tryModel {
	ri := &reqInfo{ip: info(r).ip, principal: ownDevices(&auth.Principal{Kind: store.KindClient, Owner: u.Owner})}
	var out []tryModel
	for _, e := range a.s.nodes.Catalog() {
		os := a.s.sealingOffers(ri, e.Model.ID)
		m := tryModel{ID: e.Model.ID}
		for i, jk := range a.s.offerJobKeys(r.Context(), os) {
			if jk != nil {
				m.Task = os[i].modelInfo.Task
				m.Devices = append(m.Devices, shortName(u, os[i].node))
			}
		}
		if m.Devices != nil {
			m.Kind = answerKind(m.Task)
			out = append(out, m)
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
	return "other"
}

func (a *accounts) quietDevices(u store.User, models []tryModel) ([]quietDevice, error) {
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
		d := quietDevice{Name: shortName(u, k.Name), States: []string{"off"}}
		if k.Kind != store.KindNode || slices.ContainsFunc(models, func(m tryModel) bool { return slices.Contains(m.Devices, d.Name) }) {
			continue
		}
		if n, ok := online[k.ID]; ok {
			d.States = []string{"empty"}
			if p := n.Protections; p != nil && !p.Serving {
				d.States, d.Idle, d.Reason = waitStates(p.Reason), p.IdleMinutes, p.Reason
			}
		}
		out = append(out, d)
	}
	off := func(d quietDevice) int { return slices.Index(d.States, "off") } // those last: -1 means no
	slices.SortFunc(out, func(x, y quietDevice) int { return cmp.Or(off(x)-off(y), strings.Compare(x.Name, y.Name)) })
	return out, nil
}

// waitStates sorts the reasons that the app and the node give (OwnerProtections.java, guest.go); paused: none of these.
func waitStates(reason string) []string {
	var out []string
	for _, s := range []struct {
		state string
		words []string
	}{
		{"battery", []string{"on battery"}},
		{"in-use", []string{"screen o", "user active", "CPU busy", "stay idle"}},
		{"warm", []string{"device is warm", "hot ("}},
		{"metered", []string{"metered data"}},
		{"starting", []string{"starting", "checking the device"}},
	} {
		if slices.ContainsFunc(s.words, func(w string) bool { return strings.Contains(reason, w) }) {
			out = append(out, s.state)
		}
	}
	if out == nil {
		return []string{"paused"}
	}
	return out
}
