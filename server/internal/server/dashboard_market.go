// SPDX-License-Identifier: Apache-2.0

package server

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/store"
)

// Marketplace pages of the dashboard: "My devices & prices", "Earnings", "Wallet & spend"
// for any owner (?owner=, default 1 "home"), and "Owners" (create, top up, platform fee).

var adminPrincipal = &auth.Principal{Name: "admin", Kind: auth.KindAdmin, Owner: store.HomeOwner}

func (d *dashboard) ownerParam(r *http.Request, data map[string]any) (int64, error) {
	o := store.HomeOwner
	if v, err := strconv.ParseInt(r.URL.Query().Get("owner"), 10, 64); err == nil && v > 0 {
		o = v
	}
	owners, err := d.s.st.Owners()
	data["Owners"], data["Owner"] = owners, o
	for _, x := range owners {
		if x.ID == o {
			data["OwnerName"] = x.Name
		}
	}
	return o, err
}

// marketRoute serves the marketplace pages; false when path is not one of them.
func (d *dashboard) marketRoute(w http.ResponseWriter, r *http.Request, path string, data map[string]any) bool {
	get, post := r.Method == http.MethodGet, r.Method == http.MethodPost
	switch {
	case path == "/admin/prices" && (get || post):
		d.pricesPage(w, r, data)
	case path == "/admin/earnings" && get:
		o, err := d.ownerParam(r, data)
		days, since := daysParam(r)
		rows, err2 := d.s.st.Earnings(o, since)
		if err = errors.Join(err, err2); err != nil {
			d.unreadable(w, data, err)
			return true
		}
		var gross, fee, net credits.Micro
		var req int64
		for _, x := range rows {
			req, gross, fee, net = req+x.Requests, gross+x.Gross, fee+x.Fee, net+x.Net
		}
		data["Title"], data["Rows"], data["Days"] = "Earnings", rows, days
		data["Req"], data["Gross"], data["Fee"], data["Net"] = req, gross, fee, net
		d.render(w, "earnings", data)
	case path == "/admin/wallet" && get:
		o, err := d.ownerParam(r, data)
		days, since := daysParam(r)
		ow, err2 := d.s.st.Owner(o)
		if errors.Is(err2, sql.ErrNoRows) { // ?owner= names nobody: an empty wallet, as before
			err2 = nil
		}
		hist, err3 := d.s.st.WalletHistory(o, 100)
		holds, err4 := d.s.st.OpenHolds(o, 100)
		spend, err5 := d.s.st.Spend(o, since)
		if err = errors.Join(err, err2, err3, err4, err5); err != nil {
			d.unreadable(w, data, err)
			return true
		}
		data["Title"], data["Wallet"], data["History"], data["Holds"], data["Spend"], data["Days"] = "Wallet & spend", ow, hist, holds, spend, days
		d.render(w, "wallet", data)
	case path == "/admin/owners" && (get || post):
		if post {
			if _, err := d.s.st.CreateOwner(r.PostFormValue("name")); err != nil {
				data["Error"] = err.Error()
				w.WriteHeader(http.StatusBadRequest)
			} else {
				http.Redirect(w, r, "/admin/owners", http.StatusSeeOther)
				return true
			}
		}
		d.ownersPage(w, data)
	case strings.HasPrefix(path, "/admin/owners/") && strings.HasSuffix(path, "/grant") && post:
		id, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(path, "/admin/owners/"), "/grant"), 10, 64)
		amount, perr := credits.Parse(r.PostFormValue("credits"))
		memo := strings.TrimSpace(r.PostFormValue("memo"))
		if memo == "" {
			memo = "admin top-up"
		}
		if err != nil || perr != nil || amount <= 0 {
			data["Error"] = "credits: a positive decimal with at most 6 decimals"
			w.WriteHeader(http.StatusBadRequest)
			d.ownersPage(w, data)
			return true
		}
		if err := d.s.st.Grant(id, amount, randomToken()[:32], trunc(memo, 200)); err != nil {
			data["Error"] = err.Error()
			w.WriteHeader(http.StatusBadRequest)
			d.ownersPage(w, data)
			return true
		}
		http.Redirect(w, r, "/admin/owners", http.StatusSeeOther)
	case path == "/admin/market/fee" && post:
		f, err := strconv.ParseFloat(strings.TrimSpace(r.PostFormValue("feePercent")), 64)
		if err != nil || f < 0 || f > 100 {
			data["Error"] = "fee: 0 to 100 percent"
			w.WriteHeader(http.StatusBadRequest)
			d.ownersPage(w, data)
			return true
		}
		_ = d.s.st.SetMeta(metaFeeBps, strconv.FormatInt(int64(f*100+0.5), 10))
		http.Redirect(w, r, "/admin/owners", http.StatusSeeOther)
	default:
		return false
	}
	return true
}

func (d *dashboard) ownersPage(w http.ResponseWriter, data map[string]any) {
	owners, err := d.s.st.Owners()
	if err != nil {
		d.unreadable(w, data, err)
		return
	}
	data["Title"], data["OwnerList"], data["Market"] = "Owners", owners, d.s.marketStatus()
	d.render(w, "owners", data)
}

func (d *dashboard) pricesPage(w http.ResponseWriter, r *http.Request, data map[string]any) {
	o, err := d.ownerParam(r, data)
	if err != nil {
		d.unreadable(w, data, err)
		return
	}
	if r.Method == http.MethodPost {
		in := listingInput{Node: r.PostFormValue("node"), Model: r.PostFormValue("model"), Visibility: r.PostFormValue("visibility")}
		en := r.PostFormValue("enabled") != ""
		in.Enabled = &en
		var err error
		type field struct {
			name string
			dst  **credits.Micro
		}
		fields := []field{{"price", &in.Price}, {"pricePerSecond", &in.PerSecond}}
		if d.s.creditsMode() {
			fields = nil
			if r.PostForm.Has("price") { // here an empty field follows the suggested price
				p, perr := typedPrice(r.PostFormValue("price"))
				if perr != nil {
					err = errors.New(priceNotANumber)
				}
				in.Price = &p
			}
		}
		for _, f := range fields {
			if v := strings.TrimSpace(r.PostFormValue(f.name)); v != "" {
				m, perr := credits.Parse(v)
				if perr != nil {
					err = fmt.Errorf("%s: %w", f.name, perr)
				}
				*f.dst = &m
			}
		}
		if err == nil {
			if _, code, msg := d.s.applyListing(adminPrincipal, in); code != nil {
				err = errors.New(msg)
			}
		}
		if err == nil {
			http.Redirect(w, r, "/admin/prices?owner="+strconv.FormatInt(o, 10), http.StatusSeeOther)
			return
		}
		data["Error"] = err.Error()
		w.WriteHeader(http.StatusBadRequest)
	}
	rows, err := d.s.listingRows(o)
	if err != nil {
		d.unreadable(w, data, err)
		return
	}
	if d.s.creditsMode() {
		t, _ := d.s.priceTable(time.Now())
		for i := range rows {
			if l := rows[i].Listing; l != nil && !offered(*l) && d.s.leftover(t, *l) { // what sharing it will do
				rows[i].Price = 0
			}
		}
	}
	data["Title"], data["Rows"], data["FeePercent"] = "My devices & prices", rows, float64(d.s.feeBps())/100
	data["CreditsMode"] = d.s.creditsMode()
	d.render(w, "prices", data)
}
