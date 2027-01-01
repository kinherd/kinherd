// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/export"
	"kinherd.dev/hub/server/internal/nodes"
	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/sealing"
)

// Moving an account between hubs (docs/ACCOUNTS.md, "Export and import"):
//
//	GET  /account/export                      the signed-in account's file, after a fresh passkey confirmation; also
//	                                          for a disabled account, through the export ceremony (account_export.go)
//	GET  /v1/admin/accounts/{id}/export       any account's file (admin key; ?history=0 leaves out usage and events)
//	POST /v1/admin/import                     create an account from a file (admin key): its client keys are
//	                                          re-issued and shown once, with a one-time passkey enrolment link
//	POST /v1/admin/accounts/{id}/enrolment    a new enrolment code when the first one expired
//
// The export is free: it works for disabled accounts, never for deleted ones (their sign-in is gone).

// enrolTTL is how long a passkey enrolment code is valid.
const enrolTTL = 24 * time.Hour

// ingestDeviceKey keeps the device key a node just proved (nodes.Manager.OnDeviceKey), so an export carries the
// fingerprint clients pinned. An imported device of the same owner with this fingerprint is now paired again.
func (s *Server) ingestDeviceKey(n *nodes.Node, k sealing.JobKey) {
	if n.KeyID == 0 {
		return
	}
	fp := k.Fingerprint()
	if fp == "" {
		return
	}
	claimed, err := s.st.PutDeviceKey(n.KeyID, k.Device.Alg, k.Device.Pub, fp, time.Now())
	if err != nil {
		slog.Warn("device key not recorded", "node", n.Name, "err", err)
		return
	}
	if claimed {
		slog.Info("imported device paired again", "node", n.Name, "device", sealing.Short(fp))
	}
}

// accountExport builds owner's file and adds what only the running hub knows: the models online nodes serve.
func (s *Server) accountExport(owner int64, history bool) (*export.File, error) {
	f, err := s.st.ExportAccount(owner, s.cfg.Name, store.ExportOptions{History: history})
	if err != nil {
		return nil, err
	}
	live := map[string]nodes.Info{}
	for _, n := range s.nodes.Snapshot() {
		live[n.Name] = n
	}
	for i := range f.Nodes {
		n, ok := live[f.Nodes[i].Name]
		if !ok || f.Nodes[i].AwaitingPairing {
			continue
		}
		for _, m := range n.Models {
			if len(f.Nodes[i].Models) < export.MaxList {
				f.Nodes[i].Models = append(f.Nodes[i].Models, m.ID)
			}
		}
		if !n.LastSeen.IsZero() {
			t := n.LastSeen.UTC()
			f.Nodes[i].LastSeen = &t
		}
	}
	return f, nil
}

// writeExport sends f as a download.
func writeExport(w http.ResponseWriter, f *export.File) {
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		apierr.Write(w, apierr.Internal, "encoding the export failed")
		return
	}
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Disposition", `attachment; filename="aigw-export-`+f.Account.Handle+"-"+f.ExportedAt.Format("2006-01-02")+`.json"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(append(b, '\n'))
}

// adminExport is GET /v1/admin/accounts/{id}/export.
func (s *Server) adminExport(w http.ResponseWriter, r *http.Request, u store.User) {
	f, err := s.accountExport(u.Owner, r.URL.Query().Get("history") != "0")
	if err != nil {
		writeAccountErr(w, err)
		return
	}
	s.adminEvent(u.Owner, "account-exported", info(r).ip, "by the operator")
	writeExport(w, f)
}

// adminEnrolment is POST /v1/admin/accounts/{id}/enrolment.
func (s *Server) adminEnrolment(w http.ResponseWriter, r *http.Request, u store.User) {
	code, exp, err := s.st.NewEnrolment(u.ID, enrolTTL)
	if err != nil {
		writeAccountErr(w, err)
		return
	}
	s.adminEvent(u.Owner, "enrolment-created", info(r).ip, "")
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 201, map[string]any{"account": u, "enrolment": s.enrolmentJSON(code, exp)})
}

func (s *Server) enrolmentJSON(code string, exp time.Time) map[string]any {
	out := map[string]any{"code": code, "expiresAt": exp.UTC(), "singleUse": true,
		"note": "send the link to the account's owner now: only the code's hash is kept; it registers one passkey and works once"}
	if s.cfg.PublicBase != "" {
		out["link"] = s.cfg.PublicBase + "/account/enrol?code=" + code
	}
	return out
}

// adminImport is POST /v1/admin/import: the body is an aigw-export-v1 file, untrusted (export.Decode bounds it,
// store.ImportAccount checks every name and fingerprint with the hub's own rules).
func (s *Server) adminImport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		notAllowed(w, "POST", false)
		return
	}
	if !s.cfg.Accounts.Enabled {
		apierr.Write(w, apierr.Forbidden, "accounts are off on this hub (accounts.enabled): an imported account could not sign in")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, export.MaxBytes+1)
	f, err := export.Decode(r.Body)
	var tooBig *http.MaxBytesError
	switch {
	case errors.Is(err, export.ErrTooLarge) || errors.As(err, &tooBig):
		apierr.Write(w, apierr.PayloadTooLarge, export.ErrTooLarge.Error())
		return
	case err != nil:
		apierr.Write(w, apierr.BadRequest, err.Error())
		return
	}
	if l := f.Account.Limits; l.MonthlyBytes > maxMonthlyBytes || max(l.MaxKeys, l.MaxNodes, l.RatePerMin, l.DailyQuota, l.MaxInFlight) > maxLimitValue {
		apierr.Write(w, apierr.BadRequest, "account.limits: out of range")
		return
	}
	ip := info(r).ip
	// The account gets this hub's limits for a new account. keepLimits=1 keeps the file's, for a file the operator
	// trusts (a move between the operator's own hubs).
	var lim *store.Limits
	if r.URL.Query().Get("keepLimits") != "1" {
		d := s.cfg.Accounts.Defaults
		lim = &store.Limits{MaxKeys: d.MaxKeys, MaxNodes: d.MaxNodes, RatePerMin: d.RatePerMin, DailyQuota: d.DailyQuota}
	}
	res, err := s.st.ImportAccount(s.cfg.KeyPepper, f, store.ImportOptions{MaxAccounts: s.st.MaxAccounts(s.cfg.Accounts.MaxAccounts),
		Limits: lim, Hosted: s.cfg.Hosted, EnrolTTL: enrolTTL, Actor: "admin", IP: s.storedIP(ip)})
	switch {
	case errors.Is(err, store.ErrHandleTaken):
		apierr.Write(w, apierr.Conflict, "the handle "+strconv.Quote(f.Account.Handle)+" is taken on this hub (by an account, an owner or a reserved name)")
		return
	case errors.Is(err, store.ErrTooManyAccounts):
		apierr.Write(w, apierr.Forbidden, err.Error())
		return
	case errors.Is(err, store.ErrImport):
		apierr.Write(w, apierr.BadRequest, err.Error())
		return
	case err != nil:
		slog.Error("account import", "err", err)
		apierr.Write(w, apierr.Internal, "the import failed")
		return
	}
	s.accountEvent(EventAccountCreated, res.User.Owner, res.User.ID, nil)
	s.welcomeGrant(res.User.Owner) // credits_ledger.go
	slog.Info("account imported", "owner", res.User.Owner, "keys", len(res.Keys), "nodes", res.Nodes)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 201, map[string]any{"account": res.User, "keys": res.Keys, "enrolment": s.enrolmentJSON(res.EnrolCode, res.EnrolExpires),
		"nodesAwaitingPairing": res.Nodes, "teams": res.Teams, "groups": res.Groups, "membersInvited": res.Invited, "notes": res.Notes,
		"note": "the key secrets and the enrolment code are shown once: only their hashes are kept"})
}
