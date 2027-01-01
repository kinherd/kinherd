// SPDX-License-Identifier: Apache-2.0

package server

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/recipe"
	"kinherd.dev/hub/server/internal/store"
)

// The account's credits pages (docs/CREDITS.md, "Account pages"): /account/credits and its forms. Every query
// takes the owner from the session.
func (a *accounts) credits(w http.ResponseWriter, r *http.Request, path string, sess store.AccountSession, u store.User) {
	if !a.s.creditsMode() {
		http.NotFound(w, r)
		return
	}
	get, post := r.Method == http.MethodGet, r.Method == http.MethodPost
	switch {
	case path == "/account/credits" && get:
		a.creditsPage(w, r, sess, u, nil, http.StatusOK)
	case path == "/account/credits/share" && post:
		a.creditsShare(w, r, sess, u)
	case strings.HasPrefix(path, "/account/credits/keys/") && strings.HasSuffix(path, "/reach") && post:
		a.creditsReach(w, r, sess, u, strings.TrimSuffix(strings.TrimPrefix(path, "/account/credits/keys/"), "/reach"))
	default:
		http.NotFound(w, r)
	}
}

const creditsPageSize = 50

type creditRow struct {
	ID                 int64
	At, Label, Detail  string
	Amount, State      string
	Plus, Minus, Muted bool
}

type creditDayRow struct{ Day, Spent, Earned string }

type creditPriceRow struct{ Model, S, M, L string }

type creditModel struct {
	Model, Price string
	Shared       bool
	Priced       bool
	Serving      bool // in the device's current report and the device serves now: others can use it
}

type creditDevice struct {
	Name, Full string
	Online     bool
	Paused     string // why the online device does not serve now (its owner protections), or ""
	Models     []creditModel
}

type creditKey struct {
	ID     int64
	Name   string
	Market bool
}

func (a *accounts) creditsPage(w http.ResponseWriter, r *http.Request, sess store.AccountSession, u store.User, extra map[string]any, status int) {
	data := map[string]any{"Title": "Credits", "CSRF": sess.CSRF, "User": u}
	for k, v := range extra {
		data[k] = v
	}
	now := time.Now()
	led := a.s.led()
	table, havePrices := a.s.priceTable(now)
	before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
	sum, err := led.CreditSummary(u.Owner, a.s.earnPolicy(), now)
	var entries []store.CreditEntry
	var daily store.CreditDaily
	var devices []creditDevice
	var keys []creditKey
	if err == nil {
		var err1, err2, err3 error
		entries, err1 = led.CreditEntries(u.Owner, before, creditsPageSize)
		daily, err2 = led.CreditDaily(u.Owner, now.UTC().AddDate(0, 0, -29))
		devices, keys, err3 = a.creditsDevices(u, table, havePrices)
		err = errors.Join(err1, err2, err3)
	}
	if err != nil {
		slog.Error("credits page: data not read", "owner", u.Owner, "err", err)
		data["Unavailable"] = true
		if !errors.Is(err, store.ErrNotBuilt) {
			data["Error"] = "Credits could not be read just now."
		}
		a.render(w, r, "credits", data, http.StatusServiceUnavailable)
		return
	}
	data["Available"], data["Held"], data["Pending"], data["Frozen"] = sum.Available.String(), sum.Held.String(), sum.Pending.String(), sum.Frozen.String()
	data["HasHeld"], data["HasPending"], data["HasFrozen"] = sum.Held > 0, sum.Pending > 0, sum.Frozen > 0
	if sum.NextAvailableAt != nil && sum.Pending > 0 {
		data["NextAt"] = sum.NextAvailableAt.UTC().Format("2006-01-02 15:04") + " UTC"
	}
	data["PendingWait"] = pendingWait(a.s.earnPolicy())
	data["EarnedToday"], data["EarnCap"] = sum.EarnedToday.String(), sum.EarnCap.String()
	data["HasCap"] = sum.EarnCap > 0
	data["FeePercent"] = strconv.FormatFloat(float64(a.s.feeBps())/100, 'f', -1, 64)

	data["HavePrices"] = havePrices
	if havePrices {
		data["PriceVersion"] = table.Version
		ids := make([]string, 0, len(table.Models))
		for id := range table.Models {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		var rows []creditPriceRow
		for _, id := range ids {
			s, _ := table.Price(id, credits.SizeS)
			m, _ := table.Price(id, credits.SizeM)
			l, _ := table.Price(id, credits.SizeL)
			rows = append(rows, creditPriceRow{id, s.String(), m.String(), l.String()})
		}
		data["Prices"] = rows
	}

	// history, newest first, paged by entry id
	var hist []creditRow
	for _, e := range entries {
		hist = append(hist, historyRow(e, now))
	}
	data["History"] = hist
	if len(entries) == creditsPageSize {
		data["OlderBefore"] = entries[len(entries)-1].ID
	}
	data["Paged"] = before > 0

	// 30 days by day
	spent, earned := map[string]credits.Micro{}, map[string]credits.Micro{}
	var days []string
	seen := map[string]bool{}
	note := func(day string) {
		if !seen[day] {
			seen[day] = true
			days = append(days, day)
		}
	}
	for _, x := range daily.Spend {
		spent[x.Day] += x.Spent
		note(x.Day)
	}
	for _, x := range daily.Earn {
		earned[x.Day] += x.Earned
		note(x.Day)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(days)))
	var dayRows []creditDayRow
	for _, day := range days {
		dayRows = append(dayRows, creditDayRow{day, spent[day].String(), earned[day].String()})
	}
	data["Days"] = dayRows

	data["Devices"], data["Keys"] = devices, keys
	a.render(w, r, "credits", data, status)
}

func historyRow(e store.CreditEntry, now time.Time) creditRow {
	row := creditRow{ID: e.ID, At: e.CreatedAt.UTC().Format("2006-01-02 15:04"), Amount: e.Amount.String()}
	row.Plus, row.Minus = e.Amount > 0, e.Amount < 0
	if row.Plus {
		row.Amount = "+" + row.Amount
	}
	what := e.Model
	if e.SizeClass != "" && what != "" {
		what += ", size " + string(e.SizeClass)
	}
	switch e.Kind {
	case credits.KindSpend:
		row.Label, row.Detail = "Used a shared device", what
	case credits.KindEarn:
		row.Label, row.Detail = "Earned", what
		if e.Node != "" {
			row.Detail = strings.TrimSpace(what + " on " + e.Node)
		}
		switch {
		case e.LotState == credits.LotPending && e.AvailableAt != nil && e.AvailableAt.After(now):
			row.State = "available " + e.AvailableAt.UTC().Format("2006-01-02 15:04") + " UTC"
			row.Muted = true
		case e.LotState == credits.LotPending:
			row.State, row.Muted = "pending", true
		case e.LotState == credits.LotFrozen:
			row.State, row.Muted = "on hold", true
		case e.LotState == credits.LotReversed:
			row.State, row.Muted = "reversed", true
		}
	case credits.KindFee:
		row.Label = "Fee"
	case credits.KindGrant:
		row.Label = "Credits added"
		if e.Tag == credits.TagWelcome {
			row.Label = "Welcome grant"
		}
		row.Detail = e.Memo
		if strings.EqualFold(strings.TrimSpace(row.Detail), row.Label) {
			row.Detail = "" // the memo only repeats the label
		}
	case credits.KindExpiry:
		row.Label = "Expired"
	default:
		row.Label, row.Detail = "Adjustment", e.Reason
	}
	return row
}

// creditsDevices lists the account's devices with their models (and whether each is shared for credits) and its
// client keys with whether they may use other accounts' devices.
func (a *accounts) creditsDevices(u store.User, table credits.PriceTable, havePrices bool) ([]creditDevice, []creditKey, error) {
	ks, err1 := a.s.st.OwnerKeys(u.Owner, false)
	ls, err2 := a.s.st.ListingsForOwner(u.Owner)
	if err := errors.Join(err1, err2); err != nil {
		return nil, nil, err
	}
	listed := map[string]bool{}
	for _, l := range ls {
		if l.Enabled && l.Visibility == store.VisibilityMarket {
			listed[l.Node+"\x00"+l.Model] = true
		}
	}
	live := map[int64][]string{}
	online := map[int64]bool{}
	pausedWhy := map[int64]string{}
	for _, n := range a.s.nodes.Snapshot() {
		online[n.KeyID] = n.Online
		if n.Online && n.Protections != nil && !n.Protections.Serving {
			pausedWhy[n.KeyID] = firstNonEmpty(n.Protections.Reason, "paused by its owner protections")
		}
		for _, m := range n.Models {
			live[n.KeyID] = append(live[n.KeyID], m.ID)
		}
	}
	var devs []creditDevice
	var keys []creditKey
	for _, k := range ks {
		if k.Kind != store.KindNode {
			keys = append(keys, creditKey{ID: k.ID, Name: shortName(u, k.Name), Market: k.Reach == store.ReachMarket})
			continue
		}
		have := map[string]bool{}
		var ids []string
		for _, m := range live[k.ID] {
			if !have[m] {
				have[m] = true
				ids = append(ids, m)
			}
		}
		// models a recipe installed: a node reports its models only while it serves (charging, screen off, idle),
		// so a device that has not served yet would otherwise offer nothing to share
		rs, err := a.s.st.AppliedRecipes(k.Name)
		if err != nil {
			return nil, nil, err
		}
		for _, sr := range rs {
			r, err := recipe.Parse([]byte(sr.Doc))
			if err != nil {
				continue
			}
			for _, m := range r.Models {
				if m.ID != "" && !have[m.ID] {
					have[m.ID] = true
					ids = append(ids, m.ID)
				}
			}
		}
		for key := range listed { // a model shared earlier stays switchable while its device is away
			if node, model, _ := strings.Cut(key, "\x00"); node == k.Name && !have[model] {
				have[model] = true
				ids = append(ids, model)
			}
		}
		sort.Strings(ids)
		d := creditDevice{Name: shortName(u, k.Name), Full: k.Name, Online: online[k.ID], Paused: pausedWhy[k.ID]}
		reported := map[string]bool{}
		for _, m := range live[k.ID] {
			reported[m] = true
		}
		for _, id := range ids {
			// listed from a recipe or an earlier share but not in the current report, or the device is paused:
			// shared or not, nobody can use it right now
			m := creditModel{Model: id, Shared: listed[k.Name+"\x00"+id], Serving: d.Online && d.Paused == "" && reported[id]}
			if havePrices {
				if p, ok := table.Price(id, credits.SizeS); ok {
					m.Priced, m.Price = true, p.String()
				}
			}
			d.Models = append(d.Models, m)
		}
		devs = append(devs, d)
	}
	sort.Slice(devs, func(i, j int) bool { return devs[i].Name < devs[j].Name })
	sort.Slice(keys, func(i, j int) bool { return keys[i].Name < keys[j].Name })
	return devs, keys, nil
}

// creditsShare turns one of the account's own devices' models on or off the market.
func (a *accounts) creditsShare(w http.ResponseWriter, r *http.Request, sess store.AccountSession, u store.User) {
	if a.limitedPage(w, r, sess, u, "acct-credits|"+strconv.FormatInt(u.ID, 10), 120, time.Hour) {
		return
	}
	node, model := strings.TrimSpace(r.PostFormValue("node")), strings.TrimSpace(r.PostFormValue("model"))
	_ = r.ParseForm()
	on := false
	if v := r.PostForm["on"]; len(v) > 0 { // a hidden 0 first, the switch's 1 last
		on = v[len(v)-1] == "1"
	}
	if owner, err := a.s.st.NodeOwner(node); err != nil || owner != u.Owner {
		http.NotFound(w, r) // another account's device is not found either
		return
	}
	vis := store.VisibilityPrivate
	if on {
		vis = store.VisibilityMarket
		if t, ok := a.s.priceTable(time.Now()); !ok {
			a.creditsPage(w, r, sess, u, map[string]any{"Error": "There are no prices yet, so nothing can be shared."}, http.StatusBadRequest)
			return
		} else if _, ok := t.Price(model, credits.SizeS); !ok {
			a.creditsPage(w, r, sess, u, map[string]any{"Error": model + " has no price here, so it cannot be shared for credits."}, http.StatusBadRequest)
			return
		}
	}
	yes := true
	p := &auth.Principal{Kind: store.KindClient, Owner: u.Owner, Scopes: []string{ScopeListingsWrite}}
	if _, code, msg := a.s.applyListing(p, listingInput{Node: node, Model: model, Enabled: &yes, Visibility: vis}); code != nil {
		st := code.Status
		if st < 400 {
			st = http.StatusBadRequest
		}
		a.creditsPage(w, r, sess, u, map[string]any{"Error": msg}, st)
		return
	}
	ev := "credits-unshared"
	if on {
		ev = "credits-shared"
	}
	a.event(u.Owner, ev, r, node+" "+model)
	http.Redirect(w, r, "/account/credits", http.StatusSeeOther)
}

// creditsReach sets whether one of the account's keys may use other accounts' devices.
func (a *accounts) creditsReach(w http.ResponseWriter, r *http.Request, sess store.AccountSession, u store.User, idStr string) {
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	k, err := a.s.st.KeyByID(id)
	if err != nil || k.Owner != u.Owner || k.Kind != store.KindClient || k.RevokedAt != nil {
		http.NotFound(w, r)
		return
	}
	reach := r.PostFormValue("reach")
	if !store.ValidReach(reach) {
		a.creditsPage(w, r, sess, u, map[string]any{"Error": "Choose whether this key may use other accounts' devices."}, http.StatusBadRequest)
		return
	}
	if _, err := a.s.st.UpdateKeyMarket(id, store.KeyMarket{Reach: &reach}); err != nil {
		a.creditsPage(w, r, sess, u, map[string]any{"Error": "The key could not be changed."}, http.StatusBadRequest)
		return
	}
	a.s.auth.Invalidate()
	a.event(u.Owner, "key-reach", r, fmt.Sprintf("%d %s", id, reach))
	http.Redirect(w, r, "/account/credits", http.StatusSeeOther)
}

// pendingWait says in plain words how long earnings wait before they can be spent.
func pendingWait(p credits.EarnPolicy) string {
	dur := func(d time.Duration) string {
		if d%(24*time.Hour) == 0 {
			n := int(d / (24 * time.Hour))
			if n == 1 {
				return "1 day"
			}
			return strconv.Itoa(n) + " days"
		}
		h := int(d / time.Hour)
		if h == 1 {
			return "1 hour"
		}
		return strconv.Itoa(h) + " hours"
	}
	if p.Pending <= 0 && p.PendingYoung <= 0 {
		return "Earnings can be spent at once."
	}
	s := "Earnings can be spent after " + dur(p.Pending)
	if p.YoungAge > 0 && p.PendingYoung > p.Pending {
		s += " (" + dur(p.PendingYoung) + " while the account is younger than " + dur(p.YoungAge) + ")"
	}
	return s + "."
}
