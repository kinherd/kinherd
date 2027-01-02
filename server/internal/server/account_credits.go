// SPDX-License-Identifier: Apache-2.0

package server

import (
	"database/sql"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/nodes"
	"kinherd.dev/hub/server/internal/protocol"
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
	case path == "/account/credits/stop" && post:
		a.creditsStop(w, r, sess, u)
	case path == "/account/credits/report" && post:
		a.creditsReport(w, r, sess, u)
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
	Reasons            []credits.ReportReason // what this account can report about the use, nil when it cannot
	Reported           string                 // what it has reported
}

type creditDayRow struct{ Day, Spent, Earned string }

// creditSizes are amounts per size class: small, medium and large.
type creditSizes struct{ S, M, L string }

type creditPriceRow struct {
	Model string
	Price creditSizes
	Offer string // what the market offers now
}

type creditModel struct {
	ID, Model  string // ID: of its block on the page
	Shared     bool
	Serving    bool   // in the device's current report and the device serves now: others can use it
	Paused     bool   // in PUT /v1/listings: nobody gets it, not even the owner
	Stands     bool   // it is on the market, also when it is paused and nobody can use it until that ends
	Chat       bool   // in the device's current report it is a chat model
	OwnerOnly  bool   // others never get it, shared or not: see Server.onlyForOwner
	Undecided  bool   // it is not loaded, so the device has not said yet whether others get it
	NotOffered string // why accounts that do not know the device cannot use it although it serves it; "" when OwnerOnly says it
	Priced     bool   // the table has a price, and others can get the model; the rest is empty without one

	Own, Suggested string      // the owner's price of a small request ("" when there is none), and the table's
	Asks, Gets     creditSizes // what others pay, and what of it the owner gets
	Bound, Applies string      // an own price outside the hub's bounds: "at most 50", and the price that applies
	Fixed          bool        // the bounds leave no choice
	Dearer         string      // the sizes that cost more than suggested: "small and medium"
}

type creditDevice struct {
	Name, Full string
	Online     bool
	Wait       *waiting // the online device does not serve now
	Models     []creditModel
}

// CanDo is what the owner can do with the device's models for others now, "" when none of them can be offered.
func (d creditDevice) CanDo() string {
	switch {
	case slices.ContainsFunc(d.Models, func(m creditModel) bool { return m.Priced && m.NotOffered == "" && !m.Fixed }):
		return "switch a model on for others and set its price"
	case slices.ContainsFunc(d.Models, func(m creditModel) bool { return m.Priced && m.NotOffered == "" }):
		return "switch a model on for others"
	}
	return ""
}

type creditKey struct {
	ID       int64
	Name     string
	Market   bool
	Limit    string // most credits for one request, "" when the key has no limit of its own
	Cheapest bool   // the cheapest device first
}

// creditTyped is what somebody typed into a form that was refused: the page shows it again in block At.
type creditTyped struct {
	At, Text string
	Cheapest bool
}

// typedCredits reads an amount somebody typed. One comma is a decimal point, because many phones offer no other key for it;
// credits.Parse refuses what has another comma or point beside it.
func typedCredits(s string) (credits.Micro, error) {
	return credits.Parse(strings.Replace(s, ",", ".", 1))
}

const priceNotANumber = "Write the price as a number, such as 10 or 4.5."

// typedPrice reads a typed price: empty is 0, which follows the suggested price.
func typedPrice(s string) (credits.Micro, error) {
	if strings.TrimSpace(s) == "" {
		return 0, nil
	}
	return typedCredits(s)
}

func sizesOf(p credits.Prices) creditSizes {
	return creditSizes{p[credits.SizeS].String(), p[credits.SizeM].String(), p[credits.SizeL].String()}
}

func (a *accounts) creditsPage(w http.ResponseWriter, r *http.Request, sess store.AccountSession, u store.User, extra map[string]any, status int) {
	data := map[string]any{"Title": "Credits", "CSRF": sess.CSRF, "User": u, "OnlyYou": onlyYou, "OnlySigned": onlySigned}
	for k, v := range extra {
		data[k] = v
	}
	now := time.Now()
	led := a.s.led()
	table, havePrices := a.s.priceTable(now)
	before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
	sum, err := led.CreditSummary(u.Owner, a.s.earnPolicy(), now)
	var entries []store.CreditEntry
	var reported map[int64]string
	var daily store.CreditDaily
	var devices []creditDevice
	var keys []creditKey
	if err == nil {
		var err1, err2, err3 error
		entries, err1 = led.CreditEntries(u.Owner, before, creditsPageSize)
		daily, err2 = led.CreditDaily(u.Owner, now.UTC().AddDate(0, 0, -29))
		devices, keys, err3 = a.creditsDevices(u, table, havePrices)
		err = errors.Join(err1, err2, err3)
		if n := len(entries); err == nil && n > 0 {
			reported, err = a.s.st.ReportedBy(u.Owner, entries[n-1].ID, entries[0].ID)
		}
	}
	if at := r.URL.Query().Get("stopped"); err == nil && at != "" {
		data["Stopped"], err = a.stoppedAt(u, at)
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
	data["HasFrozen"] = sum.Frozen > 0
	if sum.NextAvailableAt != nil && sum.Pending > 0 {
		data["NextAt"] = sum.NextAvailableAt.UTC().Format("2006-01-02 15:04") + " UTC"
	}
	data["PendingWait"] = pendingWait(a.s.earnPolicy())
	data["EarnedToday"], data["EarnCap"] = sum.EarnedToday.String(), sum.EarnCap.String()
	data["HasCap"] = sum.EarnCap > 0
	if most := a.s.earnPolicy().PairCap(); most > 0 {
		data["PairCap"] = most.String()
	}
	data["FeePercent"] = strconv.FormatFloat(float64(a.s.feeBps())/100, 'f', -1, 64)

	data["HavePrices"] = havePrices
	if havePrices {
		data["PriceVersion"] = table.Version
		offers := map[string]string{}
		for _, m := range a.s.marketRows() {
			what := "devices"
			if m.Listings == 1 {
				what = "device"
			}
			offers[m.Model] = fmt.Sprintf("%d %s, from %s", m.Listings, what, m.MinPrice)
		}
		suggested := table.PricesOf()
		var rows []creditPriceRow
		var dearest credits.Micro
		for _, id := range slices.Sorted(maps.Keys(suggested)) {
			row := creditPriceRow{id, sizesOf(suggested[id]), firstNonEmpty(offers[id], "none")}
			if small := suggested[id][credits.SizeS]; small > dearest {
				dearest, data["Example"] = small, row
			}
			rows = append(rows, row)
		}
		data["Prices"] = rows
	}

	// history, newest first, paged by entry id
	var hist []creditRow
	for _, e := range entries {
		row := historyRow(e, now)
		side := map[string]string{credits.KindSpend: credits.SideBuyer, credits.KindEarn: credits.SideSeller}[e.Kind]
		if reason, ok := reported[e.ID]; ok {
			row.Reported = firstNonEmpty(credits.ReportText(side, reason), reason)
		} else if e.Counterparty != 0 {
			row.Reasons = credits.ReportReasons[side]
		}
		if row.Reported != "" || row.Reasons != nil {
			data["Uses"] = true
		}
		hist = append(hist, row)
	}
	data["History"], data["ReportDays"] = hist, pairDetailDays
	if len(entries) == creditsPageSize {
		data["OlderBefore"] = entries[len(entries)-1].ID
	}
	data["Paged"] = before > 0
	if before > 0 {
		data["Query"] = template.URL("?before=" + strconv.FormatInt(before, 10))
	}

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

	data["Devices"], data["Keys"], data["Groups"] = devices, keys, a.s.groupsEnabled()
	offering := slices.ContainsFunc(devices, func(d creditDevice) bool {
		return slices.ContainsFunc(d.Models, func(m creditModel) bool { return m.Stands })
	})
	data["Offering"] = offering
	if offering { // again, since the button was used
		delete(data, "Stopped")
	}
	data["NothingLeft"] = !offering && data["Stopped"] == "" // the button found nothing, for example when it was tapped twice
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
	listings := map[string]store.Listing{}
	for _, l := range ls {
		listings[l.Node+"\x00"+l.Model] = l
	}
	live := map[int64]map[string]protocol.Model{}
	notOffered := map[string]string{} // by block
	online := map[int64]bool{}
	wait := map[int64]*waiting{}
	for _, n := range a.s.nodes.Snapshot() {
		if !slices.ContainsFunc(ks, func(k store.Key) bool { return k.ID == n.KeyID }) {
			continue
		}
		online[n.KeyID] = n.Online
		if n.Online {
			wait[n.KeyID] = waitingFor(n.Protections)
		}
		if live[n.KeyID] == nil {
			live[n.KeyID] = map[string]protocol.Model{}
		}
		for _, m := range n.Models {
			live[n.KeyID][m.ID] = m
			notOffered[shareBlock(n.KeyID, m.ID)] = a.s.whyNotOffered(n, m)
		}
	}
	var devs []creditDevice
	var keys []creditKey
	for _, k := range ks {
		if k.Kind != store.KindNode {
			key := creditKey{ID: k.ID, Name: shortName(u, k.Name), Market: k.Reach == store.ReachMarket, Cheapest: k.Routing == store.RoutingCheapest}
			if k.MaxPrice != nil {
				key.Limit = k.MaxPrice.String()
			}
			keys = append(keys, key)
			continue
		}
		have := map[string]bool{}
		var ids []string
		for id := range live[k.ID] {
			have[id] = true
			ids = append(ids, id)
		}
		// models a recipe installed: an older node reports its models only while it serves, so a device that has not
		// served yet would otherwise offer nothing to share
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
		for _, l := range ls { // a model shared or given a price earlier can be changed while its device is away
			if l.Node == k.Name && !have[l.Model] && (l.Visibility == store.VisibilityMarket || l.Price > 0) {
				have[l.Model] = true
				ids = append(ids, l.Model)
			}
		}
		sort.Strings(ids)
		d := creditDevice{Name: shortName(u, k.Name), Full: k.Name, Online: online[k.ID], Wait: wait[k.ID]}
		for _, id := range ids {
			// listed from a recipe or an earlier share but not in the current report, or the device waits:
			// shared or not, nobody can use it right now
			l := listings[k.Name+"\x00"+id]
			mo, reported := live[k.ID][id]
			m := creditModel{ID: shareBlock(k.ID, id), Model: id, Shared: offered(l), Serving: d.Online && d.Wait == nil && reported,
				Paused: l.ID != 0 && !l.Enabled, Stands: l.Visibility == store.VisibilityMarket,
				Chat: reported && mo.Task == protocol.TaskChat, OwnerOnly: reported && a.s.onlyForOwner(mo), Undecided: reported && a.s.undecided(mo)}
			if !m.OwnerOnly {
				m.NotOffered = notOffered[m.ID]
			}
			if havePrices && !m.OwnerOnly {
				l.Model = id
				if !m.Shared && a.s.leftover(table, l) { // what the switch will do
					l.Price = 0
				}
				a.s.showPrice(&m, table, l)
			}
			d.Models = append(d.Models, m)
		}
		devs = append(devs, d)
	}
	sort.Slice(devs, func(i, j int) bool { return devs[i].Name < devs[j].Name })
	sort.Slice(keys, func(i, j int) bool { return keys[i].Name < keys[j].Name })
	return devs, keys, nil
}

// showPrice fills in what the page says about the price of listing l, if its model has one.
func (s *Server) showPrice(m *creditModel, t credits.PriceTable, l store.Listing) {
	suggested, priced := t.Price(l.Model, credits.SizeS)
	if !priced {
		return
	}
	asks, gets := s.pricesOf(t, l), credits.Prices{}
	var dearer []string
	for i, c := range credits.SizeClasses {
		gets[c], _ = credits.Split(asks[c], s.feeBps())
		if asks[c] > (buyer{}).limit(t, l.Model, c) { // what a key pays that was not allowed more
			dearer = append(dearer, [...]string{"small", "medium", "large"}[i])
		}
	}
	m.Priced, m.Suggested, m.Asks, m.Gets = true, suggested.String(), sizesOf(asks), sizesOf(gets)
	if n := len(dearer) - 1; n > 0 {
		dearer = []string{strings.Join(dearer[:n], ", ") + " and " + dearer[n]}
	}
	m.Dearer = strings.Join(dearer, "")
	lo, hi := s.priceBounds(t, l.Model)
	m.Fixed = lo == hi
	if l.Price > 0 {
		m.Own, m.Applies = l.Price.String(), asks[credits.SizeS].String()
		switch {
		case l.Price > hi:
			m.Bound = "at most " + hi.String()
		case l.Price < lo:
			m.Bound = "at least " + lo.String()
		}
	}
}

// onlyYou is what the owner reads about a model that others never get: see Server.onlyForOwner.
const (
	onlyYou    = "Only you can use this model. " + onlySigned
	onlySigned = "Others get a chat model from your device only if it is a signed package of this hub. On a computer, llama-server must also run in its sandbox."
)

// reportsOwnerOnly reports whether node reports model now and only its owner can use it.
func (s *Server) reportsOwnerOnly(node, model string) bool {
	return slices.ContainsFunc(s.nodes.Snapshot(), func(n nodes.Info) bool {
		return n.Name == node && slices.ContainsFunc(n.Models, func(m protocol.Model) bool { return m.ID == model && s.onlyForOwner(m) })
	})
}

// shareBlock and keyBlock are the ids of the page's blocks: where a form leads back to.
func shareBlock(node int64, model string) string { return fmt.Sprintf("share-%d-%s", node, model) }
func keyBlock(id int64) string                   { return fmt.Sprintf("key-%d", id) }

// creditsShare turns one of the account's own devices' models on or off the market, or sets its price. A form with the
// field price changes only the price, so neither undoes the other.
func (a *accounts) creditsShare(w http.ResponseWriter, r *http.Request, sess store.AccountSession, u store.User) {
	if a.limitedPage(w, r, sess, u, "acct-credits|"+strconv.FormatInt(u.ID, 10), 120, time.Hour) {
		return
	}
	node, model := strings.TrimSpace(r.PostFormValue("node")), strings.TrimSpace(r.PostFormValue("model"))
	ks, err := a.s.st.OwnerKeys(u.Owner, false)
	if err != nil {
		a.unreadable(w, r, sess, u, err)
		return
	}
	i := slices.IndexFunc(ks, func(k store.Key) bool { return k.Kind == store.KindNode && k.Name == node })
	if i < 0 {
		http.NotFound(w, r) // another account's device is not found either
		return
	}
	block := shareBlock(ks[i].ID, model)
	in, ev, extra := listingInput{Node: node, Model: model}, "", map[string]any{}
	if r.PostForm.Has("price") {
		text := r.PostFormValue("price")
		ev, extra["Typed"] = "credits-price", &creditTyped{At: block, Text: text}
		price, err := typedPrice(text)
		if err != nil {
			extra["Error"] = priceNotANumber
			a.creditsPage(w, r, sess, u, extra, http.StatusBadRequest)
			return
		}
		in.Price = &price
	} else {
		yes := true
		ev, in.Enabled, in.Visibility = "credits-unshared", &yes, store.VisibilityPrivate
		if v := r.PostForm["on"]; len(v) > 0 && v[len(v)-1] == "1" { // a hidden 0 first, the switch's 1 last
			ev, in.Visibility = "credits-shared", store.VisibilityMarket
		}
	}
	p := &auth.Principal{Kind: store.KindClient, Owner: u.Owner, Scopes: []string{ScopeListingsWrite}}
	if _, code, msg := a.s.applyListing(p, in); code != nil {
		st := code.Status
		if st < 400 {
			st = http.StatusBadRequest
		}
		if rest, ok := strings.CutPrefix(msg, "price: "); ok {
			msg = "Price: " + rest + "."
		}
		extra["Error"] = msg
		a.creditsPage(w, r, sess, u, extra, st)
		return
	}
	a.event(u.Owner, ev, r, node+" "+model)
	http.Redirect(w, r, "/account/credits#"+block, http.StatusSeeOther)
}

// creditsStop ends the offers of all the account's devices. The page it returns to names what this step switched off.
// Its limit is its own: changing prices all day does not use it up.
func (a *accounts) creditsStop(w http.ResponseWriter, r *http.Request, sess store.AccountSession, u store.User) {
	if a.limitedPage(w, r, sess, u, "acct-credits-stop|"+strconv.FormatInt(u.ID, 10), 120, time.Hour) {
		return
	}
	now := time.Now()
	ls, err := a.s.st.StopOffering(u.Owner, now)
	if err != nil {
		slog.Error("ending an account's offers failed", "owner", u.Owner, "err", err)
		a.creditsPage(w, r, sess, u, map[string]any{"Error": "Your offers could not be changed just now. Try again."}, http.StatusServiceUnavailable)
		return
	}
	if len(ls) > 0 {
		a.event(u.Owner, "credits-stopped", r, strconv.Itoa(len(ls)))
	}
	http.Redirect(w, r, "/account/credits?stopped="+strconv.FormatInt(now.UnixMilli(), 10), http.StatusSeeOther)
}

// stoppedAt names the offers that the account ended at that millisecond and that are still off, "" when there are none.
func (a *accounts) stoppedAt(u store.User, at string) (string, error) {
	ls, err := a.s.st.ListingsForOwner(u.Owner)
	var names []string
	for _, l := range ls {
		if l.Visibility == store.VisibilityPrivate && strconv.FormatInt(l.UpdatedAt.UnixMilli(), 10) == at {
			name := l.Model + " on " + shortName(u, l.Node)
			if !l.Enabled {
				name += " (still paused)"
			}
			names = append(names, name)
		}
	}
	if n := len(names) - 10; n > 0 {
		names = append(names[:10], fmt.Sprintf("%d more", n))
	}
	return strings.Join(names, ", "), err
}

// creditsReport reports the use of one line of the account's history.
func (a *accounts) creditsReport(w http.ResponseWriter, r *http.Request, sess store.AccountSession, u store.User) {
	if a.limitedPage(w, r, sess, u, "acct-credits|"+strconv.FormatInt(u.ID, 10), 120, time.Hour) {
		return
	}
	entry, _ := strconv.ParseInt(r.PostFormValue("entry"), 10, 64)
	now := time.Now()
	_, dup, err := a.s.st.ReportUse(u.Owner, entry, r.PostFormValue("reason"), now)
	refuse := func(status int, msg string) {
		a.creditsPage(w, r, sess, u, map[string]any{"Error": msg}, status)
	}
	switch {
	case errors.Is(err, sql.ErrNoRows): // another account's line is not found either
		http.NotFound(w, r)
		return
	case errors.Is(err, store.ErrCreditInput):
		refuse(http.StatusBadRequest, "Choose what was wrong, then send the report.")
		return
	case errors.Is(err, store.ErrReportLimit):
		w.Header().Set("Retry-After", strconv.Itoa(untilTomorrow(now)))
		refuse(http.StatusTooManyRequests, fmt.Sprintf("You have sent %d reports today, and no more are possible. Report this use tomorrow.", credits.ReportsPerDay))
		return
	case err != nil:
		slog.Error("storing a report failed", "owner", u.Owner, "err", err)
		refuse(http.StatusServiceUnavailable, "Your report could not be stored just now. Try again.")
		return
	}
	if !dup {
		a.s.creditsNudge()
		a.event(u.Owner, "credits-reported", r, "") // not which use: this line stays longer than the report
	}
	to := "/account/credits"
	if before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64); before > 0 {
		to += "?before=" + strconv.FormatInt(before, 10)
	}
	http.Redirect(w, r, to+"#use-"+strconv.FormatInt(entry, 10), http.StatusSeeOther)
}

// creditsReach sets whether one of the account's keys may use other accounts' devices, and with the field maxPrice what
// the key may spend there.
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
	var change store.KeyMarket
	reach, text := r.PostFormValue("reach"), strings.TrimSpace(r.PostFormValue("maxPrice"))
	setLimit := r.PostForm.Has("maxPrice")
	setReach := !setLimit || r.PostForm.Has("reach") // the form with the limit leaves the reach alone
	if setReach {
		if !store.ValidReach(reach) {
			a.creditsPage(w, r, sess, u, map[string]any{"Error": "Choose whether this key may use other accounts' devices."}, http.StatusBadRequest)
			return
		}
		change.Reach = &reach
	}
	if setLimit {
		box := r.PostForm["cheapest"] // a hidden 0 first, the box's 1 last
		cheapest := len(box) > 0 && box[len(box)-1] == "1"
		most, err := typedCredits(text)
		switch {
		case text == "":
			change.ClearMaxPrice = true
		case err != nil || most < 0:
			a.creditsPage(w, r, sess, u, map[string]any{"Error": "Write the limit as a number, such as 10 or 4.5.",
				"Typed": &creditTyped{keyBlock(id), text, cheapest}}, http.StatusBadRequest)
			return
		default:
			change.MaxPrice = &most
		}
		routing := store.RoutingBalanced
		if cheapest {
			routing = store.RoutingCheapest
		}
		if cheapest || len(box) > 0 && k.Routing == store.RoutingCheapest { // the operator's "fastest" stays
			change.Routing = &routing
		}
	}
	if _, err := a.s.st.UpdateKeyMarket(id, change); err != nil {
		a.creditsPage(w, r, sess, u, map[string]any{"Error": "The key could not be changed."}, http.StatusBadRequest)
		return
	}
	a.s.auth.Invalidate()
	if setReach {
		a.event(u.Owner, "key-reach", r, fmt.Sprintf("%d %s", id, reach))
	}
	if setLimit {
		a.event(u.Owner, "key-limit", r, strconv.FormatInt(id, 10))
	}
	http.Redirect(w, r, "/account/credits#"+keyBlock(id), http.StatusSeeOther)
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
