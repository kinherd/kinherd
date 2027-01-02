// SPDX-License-Identifier: Apache-2.0

package server

import (
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/releases"
	"kinherd.dev/hub/server/internal/store"
)

// Owner-scoped account pages (docs/ACCOUNTS.md): every query takes the owner from the session, never the request.

func (a *accounts) ownerRoute(w http.ResponseWriter, r *http.Request, path string, sess store.AccountSession, u store.User, token string) {
	get, post := r.Method == http.MethodGet, r.Method == http.MethodPost
	switch {
	case path == "/account/welcome" && get:
		a.welcome(w, r, sess, u, token)
	case path == "/account/keys" && post:
		a.createKey(w, r, sess, u)
	case strings.HasPrefix(path, "/account/keys/") && strings.HasSuffix(path, "/revoke") && post:
		id, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(path, "/account/keys/"), "/revoke"), 10, 64)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		node, paired := a.s.pairedNode(id)
		if err := a.s.st.RevokeOwnerKey(u.Owner, id); err != nil {
			a.homeWith(w, r, sess, u, map[string]any{"Error": "No such key."}, http.StatusNotFound)
			return
		}
		a.s.revoked(id, node, paired)
		a.event(u.Owner, "key-revoked", r, strconv.FormatInt(id, 10))
		back, notice := "/account", "key-revoked"
		if paired {
			notice = "device-removed"
		}
		if r.PostFormValue("back") == "devices" {
			back = "/account/devices"
		}
		http.Redirect(w, r, back+"?notice="+notice, http.StatusSeeOther)
	case path == "/account/credits" || strings.HasPrefix(path, "/account/credits/"): // account_credits.go
		a.credits(w, r, path, sess, u)
	case path == "/account/groups" || strings.HasPrefix(path, "/account/groups/"):
		a.groups(w, r, path, sess, u)
	case path == "/account/devices" && get:
		a.devicesPage(w, r, map[string]any{"Title": "Devices", "CSRF": sess.CSRF, "User": u,
			"Code": r.URL.Query().Get("code")}, u, http.StatusOK)
	case path == "/account/devices" && post:
		a.deviceDecision(w, r, sess, u)
	case path == "/account/devices/pair" && post:
		a.createPairingCode(w, r, sess, u)
	case strings.HasPrefix(path, "/account/devices/pair/") && strings.HasSuffix(path, "/cancel") && post:
		id, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(path, "/account/devices/pair/"), "/cancel"), 10, 64)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		if err := a.s.st.CancelOwnerPairing(u.Owner, id); err != nil { // another account's code is not found either
			a.devicesPage(w, r, map[string]any{"Title": "Devices", "CSRF": sess.CSRF, "User": u, "Error": "No such pairing code."}, u, http.StatusNotFound)
			return
		}
		a.event(u.Owner, "pairing-code-cancelled", r, strconv.FormatInt(id, 10))
		http.Redirect(w, r, "/account/devices", http.StatusSeeOther)
	default:
		http.NotFound(w, r)
	}
}

// userCodeLabel formats a typed device code as XXXX-XXXX for display ("" when it is not a code).
func userCodeLabel(code string) string {
	c := store.NormCode(code)
	if c == "" {
		return ""
	}
	return c[:4] + "-" + c[4:]
}

// keyPrefix namespaces an account's key (and node) names: names are unique across the hub.
func keyPrefix(u store.User) string { return u.Handle + "." }

func shortName(u store.User, name string) string { return strings.TrimPrefix(name, keyPrefix(u)) }

func (a *accounts) createKey(w http.ResponseWriter, r *http.Request, sess store.AccountSession, u store.User) {
	if a.limitedPage(w, r, sess, u, "acct-keys|"+strconv.FormatInt(u.ID, 10), 20, time.Hour) {
		return
	}
	name := strings.TrimSpace(r.PostFormValue("name"))
	l, ok := a.s.st.AccountLimits(u.Owner)
	if !ok {
		a.unreadable(w, r, sess, u, errLimitsUnreadable)
		return
	}
	var scopes []string
	_ = r.ParseForm()
	for _, v := range r.PostForm["scopes"] { // model chips and the free-text field; none picked = every model
		scopes = append(scopes, strings.FieldsFunc(v, func(c rune) bool { return c == ',' || c == ' ' })...)
	}
	if len(scopes) == 0 {
		scopes = []string{"*"}
	}
	reach := store.ReachOwn
	if a.s.creditsMode() && r.PostFormValue("credits") == "1" { // opt-in per key: the form checkbox starts unchecked
		reach = store.ReachMarket
	}
	// No rate or quota: the account's hold, the present ones at any time.
	nk := store.NewKey{Name: keyPrefix(u) + name, Kind: store.KindClient, Scopes: scopes, Owner: u.Owner, Reach: reach, Local: r.PostFormValue("local") == "1",
		Shared: r.PostFormValue("shared") == "1" && a.s.groupsEnabled()}
	if nk.Local && a.s.cfg.Hosted { // the home network is not reachable from a hosted service
		a.homeWith(w, r, sess, u, map[string]any{"Error": "This service runs in the cloud, so a key cannot be limited to your home network. Turn that option off."}, http.StatusBadRequest)
		return
	}
	k, secret, err := a.s.st.CreateOwnerKey(a.s.cfg.KeyPepper, nk, l.MaxKeys)
	if err != nil {
		msg := err.Error()
		if errors.Is(err, store.ErrNameTaken) {
			msg = "You already have a key with this name."
		} else if strings.HasPrefix(msg, "name:") {
			msg = "Name: letters, digits, dots, dashes and underscores."
		}
		a.homeWith(w, r, sess, u, map[string]any{"Error": msg}, http.StatusBadRequest)
		return
	}
	a.event(u.Owner, "key-created", r, shortName(u, k.Name))
	// Post, redirect, get: the secret is shown once on the overview, and a reload does not create the key again.
	tok := ""
	if c, err := r.Cookie(accountCookie); err == nil {
		tok = c.Value
	}
	a.mu.Lock()
	for h, f := range a.keyFlash {
		if time.Now().After(f.exp) {
			delete(a.keyFlash, h)
		}
	}
	a.keyFlash[store.TokenHash(tok)] = flashKey{secret: secret, name: shortName(u, k.Name),
		market: reach == store.ReachMarket, shared: nk.Shared, exp: time.Now().Add(10 * time.Minute)}
	a.mu.Unlock()
	http.Redirect(w, r, "/account", http.StatusSeeOther)
}

func (a *accounts) home(w http.ResponseWriter, r *http.Request, sess store.AccountSession, u store.User, token string) {
	a.mu.Lock()
	f, ok := a.keyFlash[store.TokenHash(token)]
	delete(a.keyFlash, store.TokenHash(token))
	a.mu.Unlock()
	if !ok || time.Now().After(f.exp) {
		a.homeWith(w, r, sess, u, nil, http.StatusOK)
		return
	}
	if !a.homeWith(w, r, sess, u, map[string]any{"Secret": f.secret, "NewKey": f.name, "NewMarket": f.market, "NewShared": f.shared,
		"OpenAIURL": a.s.cfg.PublicBase + "/openai/v1"}, http.StatusOK) { // not shown yet: the next load shows it
		a.mu.Lock()
		a.keyFlash[store.TokenHash(token)] = f
		a.mu.Unlock()
	}
}

type acctNode struct {
	ID                             int64
	Name, Link, AppVersion, Device string
	Online                         bool
	Models                         []string
	Mac, NewMac                    bool     // NewMac: this hub has a newer version for it, which a Mac does not install itself
	Wait                           *waiting // the online device does not serve now
	LastSeen                       time.Time
	Served, Failures               int64
}

type acctKey struct {
	ID                    int64
	Name, Prefix, Scopes  string
	Local, Shared, Market bool
	CreatedAt             time.Time
	LastUsedAt            *time.Time
	Requests, Errors, Avg int64
}

// homeWith shows the overview with extra on it; false when the account could not be read.
func (a *accounts) homeWith(w http.ResponseWriter, r *http.Request, sess store.AccountSession, u store.User, extra map[string]any, status int) bool {
	data := map[string]any{"Title": "Overview", "CSRF": sess.CSRF, "User": u}
	for k, v := range extra {
		data[k] = v
	}
	if err := a.overview(data, u); err != nil {
		a.unreadable(w, r, sess, u, err)
		return false
	}
	if a.s.creditsMode() {
		if sum, err := a.s.led().CreditSummary(u.Owner, a.s.earnPolicy(), time.Now()); err == nil {
			data["CreditsAvailable"] = sum.Available.String()
		}
	}
	if a.s.cfg.Hosted && a.s.creditsMode() {
		a.twoWays(data, u)
	}
	base := a.s.hubBase(r)
	data["BaseURL"] = base
	data["TryCurl"], data["SealedOnly"] = tryCurl(base, a.s.cfg.Hosted), a.s.cfg.Hosted
	a.render(w, r, "home", data, status)
	return true
}

// ownWay is where the account stands with its own devices.
type ownWay struct {
	State  string // none, offline, empty (no model), waiting (a device waits, or none of the models can be used now) or ready
	Device string // waiting: the device that Wait and Models are of, "" when none says that it waits
	Wait   *waiting
	Old    bool // a node with a chat model is too old to answer sealed chats
	Models []string
	More   int // further models that are not named
}

// marketWay is what other accounts offer now and whether the account has a key for it.
type marketWay struct {
	Unread bool // the listings could not be read
	Models []string
	More   int
	From   string // the lowest price of a small request
	Key    bool
}

// twoWays adds what the overview of a hosted hub with credits says about its two uses, after overview. Its guide also ends
// for somebody without a device, once a request ran on the market.
func (a *accounts) twoWays(data map[string]any, u store.User) {
	devices, keys := data["Nodes"].([]acctNode), data["Keys"].([]*acctKey)
	own, market := ownWay{State: "none"}, marketWay{}
	for _, k := range keys {
		market.Key = market.Key || k.Market
	}
	guide := len(devices) == 0 || !data["StepRequest"].(bool)
	if guide { // when a key was last used does not tell: it may have been before its switch was on
		es, _ := a.s.led().CreditEntries(u.Owner, 0, 200)
		guide = !slices.ContainsFunc(es, func(e store.CreditEntry) bool { return e.Kind == credits.KindSpend })
	}
	data["Guide"] = guide

	p := &auth.Principal{Kind: store.KindClient, Owner: u.Owner, Reach: store.ReachOwn}
	refuse := a.s.refuseSealedChat()
	var ids []string
	for _, e := range a.s.nodes.Catalog() {
		cands := a.s.nodes.Candidates(e.Model.ID)
		visible, usable := a.s.visibleNodes(p, e.Model.ID, cands), false
		for _, c := range cands {
			if _, ok := visible[c.Name]; !ok {
				continue
			}
			if c.Model.Task == protocol.TaskChat && refuse[c.Name] {
				own.Old = true
			} else if a.s.nodes.JobKey(c.Name) != nil { // a hosted hub passes on sealed requests only
				usable = true
			}
		}
		if usable {
			ids = append(ids, e.Model.ID)
		}
	}
	for _, d := range devices {
		switch {
		case d.Online && (d.Wait != nil || len(d.Models) > 0): // an older node lists no model while it waits
			own.State = "waiting"
			if d.Wait != nil && (own.Wait == nil || len(own.Models) == 0 && len(d.Models) > 0) { // rather one that names its models
				own.Device, own.Wait = d.Name, d.Wait
				own.Models, own.More = firstFew(d.Models)
			}
		case d.Online && own.State != "waiting":
			own.State = "empty"
		case own.State == "none":
			own.State = "offline"
		}
	}
	if len(ids) > 0 {
		own.State = "ready"
		own.Models, own.More = firstFew(ids)
	}

	ls, err := a.s.st.MarketListings()
	market.Unread = err != nil
	ls = a.s.forSale(slices.DeleteFunc(ls, func(l store.Listing) bool { return l.Owner == u.Owner }))
	if len(ls) > 0 {
		from := ls[0].Price
		ids = nil
		for _, l := range ls {
			ids, from = append(ids, l.Model), min(from, l.Price)
		}
		slices.Sort(ids)
		market.Models, market.More = firstFew(slices.Compact(ids))
		market.From = from.String()
	}
	data["Own"], data["Market"] = own, market
}

// firstFew is the first three of ids and how many follow.
func firstFew(ids []string) ([]string, int) {
	n := min(len(ids), 3)
	return ids[:n], len(ids) - n
}

// tryCurl is the first request of both checklists. Hosted mode refuses plaintext model calls (hosted.go), so there it
// lists the models the key may use; running one needs a client that seals the job to the device.
func tryCurl(base string, hosted bool) string {
	if hosted {
		return "curl -H 'Authorization: Bearer YOUR_KEY' " + base + "/v1/models"
	}
	return "curl " + base + "/openai/v1/chat/completions \\\n  -H 'Authorization: Bearer YOUR_KEY' \\\n  -H 'Content-Type: application/json' \\\n" +
		"  -d '{\"model\":\"YOUR_MODEL\",\"messages\":[{\"role\":\"user\",\"content\":\"Hello\"}]}'"
}

// overview fills the home page with the owner's nodes, client keys, usage over the last 7 days and limits.
func (a *accounts) overview(data map[string]any, u store.User) error {
	l, ok := a.s.st.AccountLimits(u.Owner)
	if !ok {
		return errLimitsUnreadable
	}
	data["Limits"] = l
	keys, err := a.s.st.OwnerKeys(u.Owner, false)
	if err != nil {
		return err
	}
	usage, err := a.s.st.UsageOf(store.Day(time.Now().AddDate(0, 0, -6)), u.Owner)
	if err != nil {
		return err
	}
	nodeKeys := map[int64]store.Key{}
	byName := map[string]*acctKey{}
	var clients []*acctKey
	for _, k := range keys {
		if k.Kind == store.KindNode {
			nodeKeys[k.ID] = k
			continue
		}
		ak := &acctKey{ID: k.ID, Name: shortName(u, k.Name), Prefix: k.Prefix, Scopes: strings.Join(k.Scopes, ", "),
			Local: k.Local, Shared: k.Shared, Market: k.Reach == store.ReachMarket, CreatedAt: k.CreatedAt, LastUsedAt: k.LastUsedAt}
		clients = append(clients, ak)
		byName[k.Name] = ak
	}
	browser := &acctKey{} // the page "Try it" (account_try.go): no key, its requests count with those of the keys
	byName[store.BrowserKeyName(u.Handle)] = browser
	var total, errs int64
	for _, x := range usage {
		if ak := byName[x.Key]; ak != nil {
			ak.Avg = (ak.Avg*ak.Requests + x.AvgMS*x.Requests) / max64(ak.Requests+x.Requests, 1)
			ak.Requests += x.Requests
			ak.Errors += x.Errors
			total += x.Requests
			errs += x.Errors
		}
	}
	var nodes []acctNode
	seen := map[int64]bool{}
	for _, n := range a.s.nodes.Snapshot() {
		k, ok := nodeKeys[n.KeyID]
		if !ok {
			continue
		}
		seen[n.KeyID] = true
		an := acctNode{ID: k.ID, Name: shortName(u, k.Name), Online: n.Online, AppVersion: n.AppVersion, LastSeen: n.LastSeen,
			Served: n.Served, Failures: n.Failures, Device: strings.TrimSpace(n.Device.Manufacturer + " " + n.Device.Model), Mac: strings.HasPrefix(n.Device.OS, "macOS")}
		an.Link = "via the public URL"
		if n.LANLink {
			an.Link = "over the LAN"
		}
		for _, m := range n.Models {
			an.Models = append(an.Models, m.ID)
		}
		if n.Online {
			an.Wait = waitingFor(n.Protections)
		}
		nodes = append(nodes, an)
	}
	for id, k := range nodeKeys { // paired but never connected (or long gone)
		if !seen[id] {
			an := acctNode{ID: id, Name: shortName(u, k.Name), Link: "not connected"}
			if k.LastUsedAt != nil { // the node's last connect, heartbeat or disconnect (Store.KeySeen)
				an.LastSeen = *k.LastUsedAt
			}
			nodes = append(nodes, an)
		}
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].Name < nodes[j].Name })
	data["Nodes"], data["Keys"], data["Requests7d"], data["Errors7d"] = nodes, clients, total, errs
	data["NodeCount"], data["KeyCount"] = len(nodeKeys), len(clients)
	data["Groups"] = a.s.groupsEnabled()
	if browser.Requests > 0 {
		data["BrowserPage"] = browser
	}
	// the first-run guide: each step is done once it is true
	var used bool
	for _, k := range clients {
		if k.LastUsedAt != nil || k.Requests > 0 {
			used = true
		}
	}
	data["StepDevice"], data["StepKey"], data["StepRequest"] = len(nodeKeys) > 0, len(clients) > 0, used
	data["Guide"] = len(nodeKeys) == 0 || len(clients) == 0 || !used
	var models []string
	have := map[string]bool{}
	for _, n := range nodes {
		for _, m := range n.Models {
			if !have[m] {
				have[m] = true
				models = append(models, m)
			}
		}
	}
	sort.Strings(models)
	data["ModelChoices"] = models
	return nil
}

// devicesPage renders /account/devices: the pairing form plus the account's devices.
func (a *accounts) devicesPage(w http.ResponseWriter, r *http.Request, data map[string]any, u store.User, status int) {
	err := a.overview(data, u)
	var codes []store.Pairing
	if err == nil {
		codes, err = a.s.st.OwnerLivePairings(u.Owner) // this account's live codes only, never the code itself (only its hash is kept)
	}
	if err != nil {
		csrf, _ := data["CSRF"].(string)
		a.unreadable(w, r, store.AccountSession{CSRF: csrf}, u, err)
		return
	}
	data["PairCodes"] = codes
	data["BaseURL"] = a.s.hubBase(r)
	var mac string
	data["Release"], data["AppURL"], mac = a.s.latestRelease()
	data["MacVersion"] = mac
	if nodes, _ := data["Nodes"].([]acctNode); mac != "" {
		for i, n := range nodes {
			nodes[i].NewMac = n.Mac && releases.CompareVersions(n.AppVersion, mac) < 0
		}
	}
	a.render(w, r, "devices", data, status)
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// deviceDecision looks up a device-flow request by the code the device shows and, on "approve" or "deny", decides
// it for this account. The code is sent again with the decision (never an id alone), so knowing a request id is
// not enough to claim someone else's device.
func (a *accounts) deviceDecision(w http.ResponseWriter, r *http.Request, sess store.AccountSession, u store.User) {
	data := map[string]any{"Title": "Devices", "CSRF": sess.CSRF, "User": u}
	if ok, _ := a.lim.allow("acct-device|"+strconv.FormatInt(u.ID, 10), 10, 10*time.Minute); !ok {
		data["Error"] = "Too many codes tried; wait 10 minutes."
		a.devicesPage(w, r, data, u, http.StatusTooManyRequests)
		return
	}
	code := strings.TrimSpace(r.PostFormValue("code"))
	d, err := a.s.st.DeviceAuthByUserCode(a.s.cfg.KeyPepper, code)
	if err != nil {
		data["Code"], data["Error"] = code, "No device is waiting with this code. Check it on the device's screen; codes expire after a few minutes."
		a.devicesPage(w, r, data, u, http.StatusNotFound)
		return
	}
	old, hasOld, err := a.sameNameDevice(u, d.Name)
	if err != nil {
		a.unreadable(w, r, sess, u, err)
		return
	}
	switch r.PostFormValue("decision") {
	case "approve":
		l, ok := a.s.st.AccountLimits(u.Owner)
		if !ok {
			a.unreadable(w, r, sess, u, errLimitsUnreadable)
			return
		}
		replace := hasOld && r.PostFormValue("replace") == "1"
		var err error
		var oldNode store.Key
		var oldPaired bool
		if replace {
			// the same device paired again: the old entry goes in the same transaction as the approval, so this one
			// gets its name (and with it its shared models and recipe state, which are kept by name) when it collects
			// its key, and a failed revoke leaves nothing approved
			oldNode, oldPaired = a.s.pairedNode(old.ID)
			err = a.s.st.ApproveDeviceAuthReplacing(d.ID, u.Owner, l.MaxNodes, old.ID)
		} else {
			err = a.s.st.ApproveDeviceAuthFor(d.ID, u.Owner, l.MaxNodes)
		}
		if err != nil {
			data["Error"] = err.Error()
			switch {
			case errors.Is(err, sql.ErrNoRows):
				data["Error"] = "This request is no longer waiting."
			case errors.Is(err, store.ErrReplaceGone):
				data["Error"] = "The earlier " + shortName(u, old.Name) + " was already removed; open the code again to approve without replacing."
			case errors.Is(err, store.ErrReplacePending):
				data["Error"] = "Another approved request already replaces " + shortName(u, old.Name) + "; wait until that device has paired, or remove it below."
			}
			a.devicesPage(w, r, data, u, http.StatusConflict)
			return
		}
		a.event(u.Owner, "device-approved", r, d.Name+" from "+d.IP)
		if replace {
			a.s.revoked(old.ID, oldNode, oldPaired)
			a.event(u.Owner, "device-replaced", r, old.Name)
			data["Replaced"] = shortName(u, old.Name)
		}
		data["Approved"], data["UserCode"] = d.Name, userCodeLabel(code)
		a.devicesPage(w, r, data, u, http.StatusOK)
	case "deny":
		_ = a.s.st.DecideDeviceAuth(d.ID, false)
		a.event(u.Owner, "device-denied", r, d.Name+" from "+d.IP)
		data["Denied"] = d.Name
		a.devicesPage(w, r, data, u, http.StatusOK)
	default:
		data["Code"], data["Request"] = code, viewDeviceAuth(d)
		data["UserCode"] = userCodeLabel(code)
		data["SameName"] = a.s.st.PendingDeviceAuthNamed(d.Name, d.ID)
		// device-code phishing: someone can send you a link to approve *their* device
		otherPlace := d.IP != a.s.storedIP(info(r).ip)
		data["OtherPlace"] = otherPlace
		if hasOld {
			// pairing the same device again: offer to replace the old entry. It is preselected only when the old one
			// is not connected and the request comes from the approver's own address: the request's name is chosen
			// by the device, so a request from elsewhere could be someone else's device asking to take over this
			// one's name and shared models.
			online := a.s.keyOnline(old.ID)
			data["Existing"], data["ExistingOnline"] = shortName(u, old.Name), online
			data["ReplaceChecked"] = !online && !otherPlace
		}
		a.devicesPage(w, r, data, u, http.StatusOK)
	}
}

// keyOnline: a node with this key is connected now.
func (s *Server) keyOnline(id int64) bool {
	for _, n := range s.nodes.Snapshot() {
		if n.KeyID == id && n.Online {
			return true
		}
	}
	return false
}

// sameNameDevice is the account's active device that a device-flow request named name would collide with (the poll
// would otherwise name the new one name-2).
func (a *accounts) sameNameDevice(u store.User, name string) (store.Key, bool, error) {
	full := keyPrefix(u) + name
	if len(full) > 60 {
		full = full[:60]
	}
	ks, err := a.s.st.OwnerKeys(u.Owner, false)
	for _, k := range ks {
		if k.Kind == store.KindNode && k.Name == full {
			return k, true, nil
		}
	}
	return store.Key{}, false, err
}

// createPairingCode makes a one-time pairing code owned by this account and shows it once, as a QR code plus the
// typed code and hub address, for the app's "Scan QR code".
func (a *accounts) createPairingCode(w http.ResponseWriter, r *http.Request, sess store.AccountSession, u store.User) {
	data := map[string]any{"Title": "Devices", "CSRF": sess.CSRF, "User": u}
	if ok, _ := a.lim.allow("acct-paircode|"+strconv.FormatInt(u.ID, 10), 10, time.Hour); !ok {
		data["Error"] = "Too many pairing codes made; wait a while."
		a.devicesPage(w, r, data, u, http.StatusTooManyRequests)
		return
	}
	l, ok := a.s.st.AccountLimits(u.Owner)
	n, err := a.s.st.OwnerNodeSlots(u.Owner)
	if !ok {
		err = errLimitsUnreadable
	}
	if err != nil {
		a.unreadable(w, r, sess, u, err)
		return
	}
	if n >= l.MaxNodes { // devices plus approved, uncollected requests
		data["Error"] = store.ErrNodeLimit.Error()
		a.devicesPage(w, r, data, u, http.StatusConflict)
		return
	}
	pc, err := a.s.createOwnerPairing(u.Owner)
	if err != nil {
		status := http.StatusInternalServerError
		data["Error"] = "Could not make a pairing code; try again."
		if errors.Is(err, store.ErrTooManyCodes) {
			status, data["Error"] = http.StatusTooManyRequests, "You already have open pairing codes: use one or cancel it below."
		}
		a.devicesPage(w, r, data, u, status)
		return
	}
	svg, err := qrSVG(pc.QR)
	if err != nil {
		data["Error"] = "Could not draw the QR code; type the code instead."
	}
	a.event(u.Owner, "pairing-code-created", r, strconv.FormatInt(pc.ID, 10))
	data["Pairing"], data["QR"], data["PairCode"] = pc, svg, userCodeLabel(pc.Code)
	a.devicesPage(w, r, data, u, http.StatusOK)
}
