// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/lan"
	"kinherd.dev/hub/server/internal/nodes"
	"kinherd.dev/hub/server/internal/probe"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/recipe"
	"kinherd.dev/hub/server/internal/signing"
	"kinherd.dev/hub/server/internal/store"
)

// addDevice is the "Add device" page: create a one-time pairing code and show it with its QR code.
func (d *dashboard) addDevice(w http.ResponseWriter, r *http.Request, data map[string]any) {
	data["Title"] = "Add device"
	if r.Method == http.MethodPost {
		ttl, _ := strconv.Atoi(strings.TrimSpace(r.PostFormValue("ttl")))
		pc, err := d.s.createPairing(r, r.PostFormValue("name"), ttl)
		if err != nil {
			data["Error"] = err.Error()
			w.WriteHeader(http.StatusBadRequest)
		} else {
			svg, err := qrSVG(pc.QR)
			if err != nil {
				data["Error"] = err.Error()
			}
			data["Pairing"], data["QR"] = pc, svg
			data["Expires"] = pc.ExpiresAt.UTC().Format("15:04") + " UTC"
			data["Code"] = pc.Code[:4] + "-" + pc.Code[4:]
		}
	}
	ps, err := d.s.st.Pairings()
	if err != nil && data["Pairing"] == nil { // a new code is shown only here
		d.unreadable(w, data, err)
		return
	}
	type row struct {
		store.Pairing
		Live bool
	}
	var rows []row
	now := time.Now()
	for _, p := range ps {
		rows = append(rows, row{p, p.UsedAt == nil && p.ExpiresAt.After(now)})
	}
	data["Pairings"] = rows
	data["Hub"] = d.s.cfg.Name
	data["HubBase"] = d.s.hubBase(r)
	data["RequireApproval"] = d.s.cfg.RequireNodeApproval
	data["MDNS"] = d.s.cfg.LAN.MDNS
	data["Release"], data["AppURL"] = d.s.latestRelease()
	if base, pin, lan := d.s.pairingHub(r); lan { // plain http here: another computer installs over the pinned LAN address
		data["InstallBase"], data["InstallPin"] = base, pin
	} else {
		data["OnlyHere"] = loopbackURL(base)
	}
	if d.s.cfg.LAN.CertSha256 != "" {
		data["LANFingerprint"], data["LANCertSHA256"] = lan.Fingerprint(d.s.cfg.LAN.CertSha256), d.s.cfg.LAN.CertSha256
	}
	var lanURLs []string
	for _, e := range d.s.nodes.LAN() {
		lanURLs = append(lanURLs, e.URL)
	}
	data["LANURLs"] = lanURLs
	d.render(w, "adddevice", data)
}

// loopbackURL reports whether only this machine can reach base.
func loopbackURL(base string) bool {
	u, err := url.Parse(base)
	if err != nil {
		return false
	}
	ip, err := netip.ParseAddr(u.Hostname())
	return (err == nil && ip.IsLoopback()) || strings.EqualFold(u.Hostname(), "localhost")
}

// readUploadForm reads the remaining parts of a dashboard multipart form: text fields into fields, and the
// content of file parts into files (each up to limit bytes).
func readUploadForm(r *http.Request, limit int64) (fields map[string]string, files map[string][]byte, err error) {
	mr := multipartOf(r)
	if mr == nil {
		return nil, nil, errors.New("the form must be sent as multipart/form-data")
	}
	fields, files = map[string]string{}, map[string][]byte{}
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			return fields, files, nil
		}
		if err != nil {
			return nil, nil, err
		}
		b, err := io.ReadAll(io.LimitReader(part, limit+1))
		if err != nil {
			return nil, nil, err
		}
		if int64(len(b)) > limit {
			return nil, nil, errors.New(part.FormName() + ": too large")
		}
		if part.FileName() != "" {
			if len(b) > 0 {
				files[part.FormName()] = b
			}
		} else {
			fields[part.FormName()] = string(b)
		}
	}
}

// recipesPage lists recipes and takes signed recipe uploads (a file or pasted YAML/JSON).
func (d *dashboard) recipesPage(w http.ResponseWriter, r *http.Request, data map[string]any) {
	data["Title"] = "Recipes"
	if r.Method == http.MethodPost {
		fields, files, err := readUploadForm(r, recipe.MaxBytes)
		var body []byte
		if err == nil {
			body = files["file"]
			if len(body) == 0 {
				body = []byte(strings.TrimSpace(fields["yaml"]))
			}
			if len(body) == 0 {
				err = errors.New("choose a recipe file or paste one")
			}
		}
		if err == nil {
			var rec *recipe.Recipe
			var pushed int
			rec, pushed, err = d.s.addRecipe(body, fields["replace"] != "")
			if err == nil {
				data["Stored"] = rec.ID + " v" + strconv.Itoa(rec.Version)
				data["Pushed"] = pushed
			}
		}
		if err != nil {
			data["Error"] = err.Error()
			switch {
			case errors.Is(err, store.ErrRecipeExists):
				w.WriteHeader(http.StatusConflict)
			case errors.Is(err, signing.ErrUnsigned), errors.Is(err, signing.ErrUnknownKey), errors.Is(err, signing.ErrBadSig):
				w.WriteHeader(http.StatusForbidden)
			default:
				w.WriteHeader(http.StatusBadRequest)
			}
		}
	}
	data["Recipes"] = d.s.recipeSummaries()
	data["Keys"] = d.s.keys.IDs()
	d.render(w, "recipes", data)
}

// recipePage shows one recipe: its signed document, versions and node reports.
func (d *dashboard) recipePage(w http.ResponseWriter, id string, data map[string]any) {
	rows, err := d.s.st.RecipeVersions(id)
	if err != nil {
		d.unreadable(w, data, err)
		return
	}
	if len(rows) == 0 {
		http.Error(w, "no such recipe", http.StatusNotFound)
		return
	}
	var pretty bytes.Buffer
	_ = json.Indent(&pretty, []byte(rows[0].Doc), "", "  ")
	st, err := d.s.st.RecipeStatuses(id, 200)
	if err != nil {
		d.unreadable(w, data, err)
		return
	}
	data["Title"], data["Recipe"], data["Versions"], data["Doc"], data["Status"] = rows[0].Title, rows[0], rows, pretty.String(), st
	for _, sum := range d.s.recipeSummaries() {
		if sum.ID == id {
			data["Summary"] = sum
		}
	}
	d.render(w, "recipe", data)
}

// packagesPage lists stored packages and takes uploads (an archive or the package's files).
func (d *dashboard) packagesPage(w http.ResponseWriter, r *http.Request, data map[string]any) {
	data["Title"] = "Packages"
	if d.s.pkgs == nil {
		data["Error"] = "The package store is not available (see the hub log)."
		d.render(w, "packages", data)
		return
	}
	if r.Method == http.MethodPost {
		longTransfer(w, 2*time.Hour)
		mr := multipartOf(r)
		if mr == nil {
			data["Error"] = "the form must be sent as multipart/form-data"
			w.WriteHeader(http.StatusBadRequest)
		} else if p, err := d.s.ingestPackage(r, mr, false); err != nil {
			data["Error"] = err.Error()
			w.WriteHeader(http.StatusBadRequest)
		} else {
			data["Stored"] = p.ID + " " + p.Version
		}
	}
	list, err := d.s.pkgs.List()
	if err != nil {
		data["Error"] = err.Error()
	}
	data["Packages"], data["Keys"], data["Revoked"] = list, d.s.keys.IDs(), d.s.revokedPackages()
	d.render(w, "packages", data)
}

type approvalRow struct {
	store.Approval
	Fp     *protocol.Device
	Online bool
	LiveIP string
}

// nodesPage lists nodes and, first, the paired nodes waiting for approval.
func (d *dashboard) nodesPage(w http.ResponseWriter, data map[string]any) {
	snap := d.s.nodes.Snapshot()
	list, err := d.s.st.PendingApprovals()
	keys, err2 := d.s.st.ListKeys(false)
	all, err3 := d.s.st.RecipeStatuses("", 1000)
	if err = errors.Join(err, err2, err3); err != nil {
		d.unreadable(w, data, err)
		return
	}
	var rows []approvalRow
	for _, a := range list {
		row := approvalRow{Approval: a}
		var fp protocol.Device
		if a.Device != "" && json.Unmarshal([]byte(a.Device), &fp) == nil && (fp.Manufacturer != "" || fp.Model != "") {
			row.Fp = &fp
		}
		for _, n := range snap {
			if n.KeyID == a.KeyID {
				row.Online, row.LiveIP = n.Online, n.RemoteIP
			}
		}
		rows = append(rows, row)
	}
	// The latest report per recipe for each node, so a recipe the node refused shows next to the node.
	byNode := map[string][]store.RecipeStatus{}
	seen := map[string]bool{}
	for _, st := range all { // newest first
		if k := st.Node + "\x00" + st.Recipe; !seen[k] {
			seen[k] = true
			byNode[st.Node] = append(byNode[st.Node], st)
		}
	}
	data["Title"], data["Nodes"], data["Approvals"], data["NodeRecipes"] = "Nodes", snap, rows, byNode
	data["Offline"] = offlineNodeKeys(keys, snap, list)
	d.render(w, "nodes", data)
}

// offlineNodeKeys are the active node keys with no connected node and no pending approval: a device that was
// reset or paired again (it came back under a new name) still has its old key, which only Keys showed.
func offlineNodeKeys(ks []store.Key, snap []nodes.Info, pending []store.Approval) []store.Key {
	live := map[int64]bool{}
	for _, n := range snap {
		live[n.KeyID] = true
	}
	for _, a := range pending {
		live[a.KeyID] = true
	}
	var out []store.Key
	for _, k := range ks {
		if k.Kind == store.KindNode && !live[k.ID] {
			out = append(out, k)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// nodePage is one node: its stored device probe and the estimate of every catalogue model (docs/DEVICE_PROBE.md).
func (d *dashboard) nodePage(w http.ResponseWriter, name string, data map[string]any) {
	res, err := d.s.estimateNode(name)
	if err != nil {
		http.Error(w, "no such node (not connected and no stored probe)", http.StatusNotFound)
		return
	}
	data["Title"], data["Node"], data["Estimate"] = name, name, res
	data["Priced"] = d.s.ownersSetPrices()
	for _, n := range d.s.nodes.Snapshot() {
		if n.Name == name {
			n := n
			data["Info"] = &n
		}
	}
	if sp, err := d.s.st.ProbeOf(name); err == nil {
		if p, err := probe.Parse(sp.Probe); err == nil {
			data["Probe"], data["ProbeAt"], data["ProbeExcluded"] = p, sp.ReceivedAt, sp.Excluded
		}
	}
	d.render(w, "node", data)
}

// pairPage is the device flow's verification page (verificationUrl): look up a user code.
func (d *dashboard) pairPage(w http.ResponseWriter, r *http.Request, data map[string]any) {
	data["Title"] = "Approve a device"
	code := r.URL.Query().Get("code")
	if r.Method == http.MethodPost {
		code = r.PostFormValue("code")
	}
	// A code in the link (kinherd-node pair prints one) is looked up on GET too, so the Approve and Deny card is
	// the first thing the admin sees. Looking up changes nothing; deciding stays a POST.
	if code != "" {
		req, err := d.s.st.DeviceAuthByUserCode(d.s.cfg.KeyPepper, code)
		if err != nil {
			data["Error"] = "No pending request with that code: it expired, was already decided, or is mistyped."
			w.WriteHeader(http.StatusNotFound)
		} else {
			uc := store.NormCode(code)
			if len(uc) == 8 {
				uc = uc[:4] + "-" + uc[4:]
			}
			data["Request"] = viewDeviceAuth(req)
			data["UserCode"] = uc
		}
	}
	data["Prefill"] = code
	d.render(w, "pair", data)
}

func (d *dashboard) pairDecide(w http.ResponseWriter, r *http.Request, rest string, data map[string]any) {
	idStr, action, _ := strings.Cut(rest, "/")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || (action != "approve" && action != "deny") {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	data["Title"] = "Approve a device"
	if err := d.s.st.DecideDeviceAuth(id, action == "approve"); err != nil {
		data["Error"] = "That request is no longer pending (expired or already decided)."
		w.WriteHeader(http.StatusNotFound)
	} else if action == "approve" {
		data["Done"] = "Approved: the device receives its node key on its next poll."
	} else {
		data["Done"] = "Denied: the device was told so and gets no key."
	}
	d.render(w, "pair", data)
}
