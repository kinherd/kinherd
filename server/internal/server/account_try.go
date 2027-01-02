// SPDX-License-Identifier: Apache-2.0

package server

import (
	"net/http"
	"strings"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/auth"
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
	Kind     string // what its answer is: labels, embedding, chat or other
	Devices  []string
}

// waitingDevice is a device of the person that is connected and does not serve now.
type waitingDevice struct {
	Name   string
	State  string // charging (it waits for its charger), in-use or paused
	Reason string // the device's own words, "" when it gives none
}

func (a *accounts) tryPage(w http.ResponseWriter, r *http.Request, sess store.AccountSession, u store.User) {
	a.render(w, r, "try", map[string]any{"Title": "Try your devices", "CSRF": sess.CSRF, "User": u, "Prefix": keyPrefix(u),
		"Models": a.tryModels(r, u), "Waiting": a.waitingDevices(u)}, http.StatusOK)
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
	case strings.HasSuffix(task, "-embedding"):
		return "embedding"
	}
	return "other"
}

func (a *accounts) waitingDevices(u store.User) []waitingDevice {
	var out []waitingDevice
	for _, n := range a.s.nodes.Snapshot() {
		if n.Online && n.Protections != nil && !n.Protections.Serving && a.s.ownerOfKey(n.KeyID) == u.Owner {
			out = append(out, waitingDevice{shortName(u, n.Name), waitState(n.Protections.Reason), n.Protections.Reason})
		}
	}
	return out
}

// waitState sorts the reasons that the app and the node give (OwnerProtections.java, guest.go).
func waitState(reason string) string {
	if strings.Contains(reason, "on battery") {
		return "charging"
	}
	for _, s := range []string{"screen o", "user active", "CPU busy", "stay idle"} {
		if strings.Contains(reason, s) {
			return "in-use"
		}
	}
	return "paused"
}
