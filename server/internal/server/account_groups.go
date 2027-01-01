// SPDX-License-Identifier: Apache-2.0

package server

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/store"
)

// /account/groups: trusted groups (docs/GROUPS.md). The group's owner invites accounts by name and shares some of
// its devices; members accept, and their keys that allow shared devices may then use them after their own.
func (a *accounts) groups(w http.ResponseWriter, r *http.Request, path string, sess store.AccountSession, u store.User) {
	if !a.s.groupsEnabled() {
		http.NotFound(w, r)
		return
	}
	data := map[string]any{"Title": "Groups", "CSRF": sess.CSRF, "User": u}
	st := a.s.st
	if r.Method == http.MethodPost {
		if a.limitedPage(w, r, sess, u, "acct-groups|"+strconv.FormatInt(u.ID, 10), 60, time.Hour) {
			return
		}
		gid, _ := strconv.ParseInt(r.PostFormValue("group"), 10, 64)
		var err error
		event, detail := "", ""
		switch strings.TrimPrefix(path, "/account/groups/") {
		case "create":
			var g store.Group
			g, err = st.CreateGroup(u.Owner, r.PostFormValue("name"))
			event, detail = "group-created", g.Name
		case "delete":
			err, event = st.DeleteGroup(u.Owner, gid), "group-deleted"
		case "invite":
			h := r.PostFormValue("handle")
			err, event, detail = st.InviteToGroup(u.Owner, gid, h), "group-invited", strings.ToLower(strings.TrimSpace(h))
		case "remove":
			m, _ := strconv.ParseInt(r.PostFormValue("member"), 10, 64)
			err, event, detail = st.RemoveFromGroup(u.Owner, gid, m), "group-member-removed", strconv.FormatInt(m, 10)
		case "share":
			k, _ := strconv.ParseInt(r.PostFormValue("key"), 10, 64)
			err = st.ShareNode(u.Owner, gid, k, strings.FieldsFunc(r.PostFormValue("models"), func(c rune) bool { return c == ',' || c == ' ' }))
			event, detail = "group-shared", strconv.FormatInt(k, 10)
		case "unshare":
			k, _ := strconv.ParseInt(r.PostFormValue("key"), 10, 64)
			err, event, detail = st.UnshareNode(u.Owner, gid, k), "group-unshared", strconv.FormatInt(k, 10)
		case "join":
			err, event = st.AnswerGroupInvite(u.Owner, gid, true), "group-joined"
		case "leave":
			err, event = st.AnswerGroupInvite(u.Owner, gid, false), "group-left"
		default:
			http.NotFound(w, r)
			return
		}
		if err != nil {
			data["Error"] = err.Error()
		} else {
			a.event(u.Owner, event, r, strings.TrimSpace(strconv.FormatInt(gid, 10)+" "+detail))
			a.s.nudgeEvents() // leaving or removing a member may have withdrawn provision opt-ins (store events)
			to := "/account/groups"
			if event == "group-deleted" {
				to += "?notice=group-deleted"
			}
			http.Redirect(w, r, to, http.StatusSeeOther)
			return
		}
	} else if path != "/account/groups" {
		http.NotFound(w, r)
		return
	}
	gs, err := st.GroupsOf(u.Owner)
	if err != nil {
		a.unreadable(w, r, sess, u, err)
		return
	}
	var mine, joined, invited []store.Group
	for _, g := range gs {
		for i := range g.Shares {
			g.Shares[i].Node = shortNameOf(g.OwnerName, g.Shares[i].Node)
		}
		switch {
		case g.Owner == u.Owner:
			mine = append(mine, g)
		case g.MyStatus == store.MemberActive:
			joined = append(joined, g)
		default:
			invited = append(invited, g)
		}
	}
	keys, err := st.OwnerKeys(u.Owner, false)
	if err != nil {
		a.unreadable(w, r, sess, u, err)
		return
	}
	var devices []acctKey
	for _, k := range keys {
		if k.Kind == store.KindNode {
			devices = append(devices, acctKey{ID: k.ID, Name: shortName(u, k.Name)})
		}
	}
	data["Mine"], data["Joined"], data["Invited"], data["Devices"] = mine, joined, invited, devices
	status := http.StatusOK
	if data["Error"] != nil {
		status = http.StatusBadRequest
	}
	a.render(w, r, "groups", data, status)
}

func shortNameOf(handle, name string) string { return strings.TrimPrefix(name, handle+".") }
