// SPDX-License-Identifier: Apache-2.0

package server

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/benchreg"
	"kinherd.dev/hub/server/internal/store"
)

// Registry moderation on /admin/registry (docs/DEVICE_PROBE.md "Public benchmark registry"):
//
//	POST /admin/registry/results/{id}/hide     reason?
//	POST /admin/registry/results/{id}/unhide
//	POST /admin/registry/nodes/exclude         node, owner, reason?
//	POST /admin/registry/nodes/include         node, owner
//	POST /admin/registry/owners/{id}/trust     reason?   the owner counts toward k (with the age rules)
//	POST /admin/registry/owners/{id}/untrust
//
// Every action is logged in registry_moderation and in the audit log (method MODERATE); trust changes also in the
// account events log (registry-trust / registry-untrust).

// moderationData adds the outlier flags, the excluded nodes and the moderation log to the registry page.
func (d *dashboard) moderationData(data map[string]any) error {
	all, err := d.s.st.Results(store.Filter{Latest: true, PerNode: true, Moderation: true, Limit: 100000})
	excluded, err2 := d.s.st.ExcludedNodes()
	log, err3 := d.s.st.ModerationLog(50)
	owners, err4 := d.s.st.RegistryOwners()
	reg, err5 := d.s.publicRegistry()
	data["Outliers"], data["Excluded"], data["ModLog"], data["RegOwners"] = benchreg.Outliers(all), excluded, log, owners
	data["K"], data["PublicCells"], data["Withheld"] = d.s.registryK(), len(reg.Cells), reg.Withheld
	return errors.Join(err, err2, err3, err4, err5)
}

func (d *dashboard) moderate(w http.ResponseWriter, r *http.Request, rest string) {
	reason := trunc(r.PostFormValue("reason"), 500)
	var a store.ModAction
	var err error
	switch {
	case strings.HasPrefix(rest, "results/"):
		idS, act, _ := strings.Cut(strings.TrimPrefix(rest, "results/"), "/")
		id, perr := strconv.ParseInt(idS, 10, 64)
		if perr != nil || (act != "hide" && act != "unhide") {
			http.Error(w, "unknown moderation action", http.StatusNotFound)
			return
		}
		a, err = d.s.st.SetResultHidden(id, act == "hide", "admin", reason)
	case strings.HasPrefix(rest, "owners/"):
		idS, act, _ := strings.Cut(strings.TrimPrefix(rest, "owners/"), "/")
		id, perr := strconv.ParseInt(idS, 10, 64)
		if perr != nil || (act != "trust" && act != "untrust") {
			http.Error(w, "unknown moderation action", http.StatusNotFound)
			return
		}
		if a, err = d.s.st.SetRegistryTrusted(id, act == "trust", "admin", reason); err == nil {
			_ = d.s.st.LogAccountEvent(id, "admin", "registry-"+act, d.s.storedIP(info(r).ip), reason)
		}
	case rest == "nodes/exclude" || rest == "nodes/include":
		owner, _ := strconv.ParseInt(r.PostFormValue("owner"), 10, 64)
		a, err = d.s.st.SetNodeExcluded(r.PostFormValue("node"), owner, rest == "nodes/exclude", "admin", reason)
	default:
		http.Error(w, "unknown moderation action", http.StatusNotFound)
		return
	}
	if err == store.ErrNoResult || err == store.ErrNoOwner {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	} else if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	d.s.regCache.invalidate()
	d.s.auditModeration(a, info(r).ip)
	back := "/admin/registry"
	if ref := r.PostFormValue("back"); strings.HasPrefix(ref, "/admin/registry") && !strings.Contains(ref, "//") {
		back = ref
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// auditModeration writes a moderation action to the audit log.
func (s *Server) auditModeration(a store.ModAction, ip string) {
	target := a.Node
	if a.ResultID != 0 {
		target = fmt.Sprintf("result %d (%s)", a.ResultID, a.Node)
	}
	ep := trunc(fmt.Sprintf("registry %s %s owner %d", a.Action, target, a.Owner), 200)
	s.st.Record(store.Entry{Time: time.Now().UTC(), Key: a.Actor, IP: s.storedIP(ip), Method: "MODERATE", Endpoint: ep, Node: a.Node, Status: 200})
	slog.Info("registry moderation", "action", a.Action, "result", a.ResultID, "node", a.Node, "owner", a.Owner, "actor", a.Actor)
}
