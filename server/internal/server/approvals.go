// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

// Device authorization flow parameters (docs/PAIRING.md).
const (
	deviceAuthTTL      = 15 * time.Minute
	deviceAuthInterval = 5 // seconds between polls
)

// createPairedKey creates the key a pairing produced together with its approval row and the pairing's link to
// it, in one transaction (store.CreatePairedNodeKey): pending when requireNodeApproval is on, approved when
// preApproved (an admin already approved this exact request in the device flow). A paired key must never be
// visible without its row, because a key without one counts as approved. It reports whether the key is pending.
func (s *Server) createPairedKey(pk store.PairedKey, preApproved bool) (store.Key, string, bool, error) {
	pending := s.cfg.RequireNodeApproval && !preApproved
	pk.Status = store.ApprovalApproved
	if pending {
		pk.Status = store.ApprovalPending
	}
	k, secret, err := s.st.CreatePairedNodeKey(s.cfg.KeyPepper, pk)
	if err != nil {
		slog.Error("creating the paired node key failed", "node", pk.Name, "source", pk.Source, "err", err)
		return store.Key{}, "", false, err
	}
	if !pending {
		s.nodePaired(k.ID)
	}
	return k, secret, pending, nil
}

// approveNode approves a pending key: its connected sessions start receiving jobs and recipes at once. The store comes
// first: a session that attaches later reads the approval there (nodes.WSConfig.Approved).
func (s *Server) approveNode(keyID int64) error {
	if err := s.st.DecideApproval(keyID, true); err != nil {
		return err
	}
	frame, _ := json.Marshal(protocol.Approval{Type: protocol.TypeApproval, Status: store.ApprovalApproved})
	for _, n := range s.nodes.WSNodes() { // told first: Approve lets runs and recipes go to it, and they follow the approval
		if n.KeyID != keyID || !n.Pending() {
			continue
		}
		ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
		_ = n.Send(ctx, frame)
		cancel()
	}
	for _, n := range s.nodes.Approve(keyID) {
		go push(n, s.pushRecipes)
	}
	slog.Info("node approved", "keyId", keyID)
	s.nodePaired(keyID)
	return nil
}

// rejectNode rejects a pending key and revokes it (its sessions close with 4401).
func (s *Server) rejectNode(keyID int64) error {
	if err := s.st.DecideApproval(keyID, false); err != nil {
		return err
	}
	slog.Info("node rejected", "keyId", keyID)
	return s.revoke(keyID)
}

func deviceJSON(d protocol.Device) string {
	b, _ := json.Marshal(d)
	if len(b) > 4096 {
		return ""
	}
	return string(b)
}

// nodePairDevice serves POST /v1/nodes/pair/device (no key): a headless node asks for authorization.
func (s *Server) nodePairDevice(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		notAllowed(w, "POST", false)
		return
	}
	ri := info(r)
	if ok, wait := s.pubLimit.allow("pair:"+ipBucket(ri.ip), s.cfg.Pairing.AttemptsPer10Min, 10*time.Minute); !ok {
		apierr.RetryAfter(w, wait)
		apierr.Write(w, apierr.RateLimited, "too many pairing attempts from this address; try again later")
		return
	}
	body, ok := readBody(w, r, 16<<10, apierr.Write)
	if !ok {
		return
	}
	var req struct {
		Name   string          `json:"name"`
		Device protocol.Device `json:"device"`
	}
	if len(body) > 0 && json.Unmarshal(body, &req) != nil {
		apierr.Write(w, apierr.BadRequest, `body: {"name","device":{…}}`)
		return
	}
	name := sanitizeNodeName(req.Name)
	d, deviceCode, userCode, err := s.st.CreateDeviceAuth(s.cfg.KeyPepper, name, deviceJSON(req.Device), s.storedIP(ri.ip), deviceAuthTTL, deviceAuthInterval)
	if errors.Is(err, store.ErrTooManyDeviceAuth) {
		apierr.Write(w, apierr.RateLimited, err.Error())
		return
	}
	if err != nil {
		apierr.Write(w, apierr.Internal, "could not start the authorization")
		return
	}
	base := s.hubBase(r)
	slog.Info("device authorization requested", "id", d.ID, "name", name, "ip", s.storedIP(ri.ip), "manufacturer", trunc(req.Device.Manufacturer, 64),
		"model", trunc(req.Device.Model, 64))
	w.Header().Set("Cache-Control", "no-store")
	verify, verifyFull := base+"/admin/pair", base+"/admin/pair?code="+userCode
	if s.acct.available() { // self-service hubs: the device's owner approves it in their own account (docs/ACCOUNTS.md);
		// the operator is never the suggested path (oversight and emergencies only, at /admin/pair)
		verify, verifyFull = s.cfg.PublicBase+"/account/devices", s.cfg.PublicBase+"/account/devices?code="+userCode
	}
	writeJSON(w, 200, map[string]any{"publishers": s.keys.IDs(), "deviceCode": deviceCode, "userCode": userCode, "verificationUrl": verify,
		"verificationUrlComplete": verifyFull,
		"expiresIn":               int(deviceAuthTTL.Seconds()), "interval": deviceAuthInterval})
}

// nodePairDeviceToken serves POST /v1/nodes/pair/device/token {deviceCode}: 428 authorization_pending, 429
// slow_down, 403 access_denied / expired_token, or 200 with the new node key once an admin approved.
func (s *Server) nodePairDeviceToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		notAllowed(w, "POST", false)
		return
	}
	ri := info(r)
	// Polls are guarded by the 256-bit device code and the interval; this only stops floods.
	if ok, wait := s.pubLimit.allow("pairpoll:"+ipBucket(ri.ip), 600, 10*time.Minute); !ok {
		apierr.RetryAfter(w, wait)
		apierr.Write(w, apierr.RateLimited, "too many polls from this address")
		return
	}
	body, ok := readBody(w, r, 4<<10, apierr.Write)
	if !ok {
		return
	}
	var req struct {
		DeviceCode string `json:"deviceCode"`
	}
	if json.Unmarshal(body, &req) != nil || len(req.DeviceCode) != 64 {
		apierr.Write(w, apierr.BadRequest, `body: {"deviceCode":"<64 hex>"}`)
		return
	}
	d, res, err := s.st.PollDeviceAuth(s.cfg.KeyPepper, req.DeviceCode)
	if err != nil {
		apierr.Write(w, apierr.Internal, "poll failed")
		return
	}
	switch res {
	case store.PollPending:
		w.Header().Set("Retry-After", strconv.Itoa(d.Interval))
		apierr.Write(w, apierr.AuthorizationPending, "waiting for an admin to approve this device")
		return
	case store.PollSlowDown:
		w.Header().Set("Retry-After", strconv.Itoa(d.Interval))
		apierr.Write(w, apierr.SlowDown, "polling too fast; wait "+strconv.Itoa(d.Interval)+" s between polls")
		return
	case store.PollDenied:
		if d.Owner > 0 { // an account approves its own devices (docs/ACCOUNTS.md)
			apierr.Write(w, apierr.AccessDenied, "the account owner declined this device")
			return
		}
		apierr.Write(w, apierr.AccessDenied, "an admin denied this device")
		return
	case store.PollExpired:
		apierr.Write(w, apierr.ExpiredToken, "the authorization request expired or was already used; start again")
		return
	}
	nodeName, maxNodes := d.Name, 0
	if d.Owner > 0 { // approved by an account (docs/ACCOUNTS.md): the node is the account's, under its namespace
		u, err := s.st.UserByOwner(d.Owner)
		if err != nil || u.Status != store.UserActive {
			apierr.Write(w, apierr.AccessDenied, "the account that approved this device is disabled")
			return
		}
		l, _ := s.st.AccountLimits(d.Owner)
		maxNodes = l.MaxNodes // this request is consumed now, so it no longer holds a slot; checked again in the transaction
		if n, err := s.st.OwnerNodeSlots(d.Owner); err != nil || n >= maxNodes {
			apierr.Write(w, apierr.DeviceLimit, store.ErrNodeLimit.Error())
			return
		}
		nodeName = keyPrefix(u) + d.Name
		if len(nodeName) > 60 {
			nodeName = nodeName[:60]
		}
	}
	if d.Owner == 0 && s.st.HandleOf(nodeName) != "" { // the operator's device must not sit in an account's namespace
		nodeName = strings.ReplaceAll(nodeName, ".", "-")
	}
	name := s.freeKeyName(nodeName)
	// The admin (or the account) approved this exact request after comparing its fingerprint: that is the node's
	// approval.
	k, secret, _, err := s.createPairedKey(store.PairedKey{Name: name, Source: "device", Device: d.Device, IP: d.IP, DeviceAuthID: d.ID, Owner: d.Owner, MaxNodes: maxNodes}, true)
	if errors.Is(err, store.ErrNodeLimit) {
		apierr.Write(w, apierr.DeviceLimit, err.Error())
		return
	}
	if errors.Is(err, store.ErrAccountDisabled) { // disabled since it was read above
		apierr.Write(w, apierr.AccessDenied, "the account that approved this device is disabled")
		return
	}
	if err != nil {
		apierr.Write(w, apierr.Unavailable, "pairing failed; start again")
		return
	}
	ri.node = name
	slog.Info("node paired (device flow)", "node", name, "keyId", k.ID, "request", d.ID, "ip", s.storedIP(ri.ip))
	base := s.hubBase(r)
	ups, _ := s.trustUpdatesJSON()
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, map[string]any{"nodeToken": secret, "name": name, "hubName": s.cfg.Name, "wsUrl": wsURL(base), "hub": base, "pending": false,
		"publishers":   s.publishersJSON(),
		"trustUpdates": ups,
		"note":         "store the nodeToken now: the hub keeps only its hash"})
}

// deviceAuthView is a request as shown to the admin who approves it.
type deviceAuthView struct {
	store.DeviceAuth
	Fingerprint protocol.Device `json:"fingerprint"`
}

func viewDeviceAuth(d store.DeviceAuth) deviceAuthView {
	v := deviceAuthView{DeviceAuth: d}
	_ = json.Unmarshal([]byte(d.Device), &v.Fingerprint)
	return v
}

// adminApprovals serves /v1/admin/approvals[/{keyId}/approve|reject] and /v1/admin/device-auth[…].
//
//	GET  /v1/admin/approvals                        pending paired nodes
//	POST /v1/admin/approvals/{keyId}/approve|reject
//	GET  /v1/admin/device-auth?userCode=XXXX-XXXX   look up a device request (fingerprint, IP)
//	POST /v1/admin/device-auth/{id}/approve|deny
func (s *Server) adminApprovals(w http.ResponseWriter, r *http.Request, path string) {
	if path == "/approvals" {
		if r.Method != http.MethodGet {
			notAllowed(w, "GET", false)
			return
		}
		list, err := s.st.PendingApprovals()
		if err != nil {
			apierr.Write(w, apierr.Internal, "listing approvals failed")
			return
		}
		if list == nil {
			list = []store.Approval{}
		}
		writeJSON(w, 200, map[string]any{"approvals": list, "requireNodeApproval": s.cfg.RequireNodeApproval})
		return
	}
	if path == "/device-auth" {
		if r.Method != http.MethodGet {
			notAllowed(w, "GET", false)
			return
		}
		d, err := s.st.DeviceAuthByUserCode(s.cfg.KeyPepper, r.URL.Query().Get("userCode"))
		if err != nil {
			apierr.Write(w, apierr.NotFound, "no pending device request with that code (expired, decided, or mistyped)")
			return
		}
		writeJSON(w, 200, map[string]any{"request": viewDeviceAuth(d)})
		return
	}
	rest, isDevice := strings.CutPrefix(path, "/device-auth/")
	if !isDevice {
		rest = strings.TrimPrefix(path, "/approvals/")
	}
	idStr, action, _ := strings.Cut(rest, "/")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		apierr.Write(w, apierr.NotFound, "unknown endpoint "+trunc(r.URL.Path, 80))
		return
	}
	if r.Method != http.MethodPost {
		notAllowed(w, "POST", false)
		return
	}
	switch {
	case isDevice && (action == "approve" || action == "deny"):
		err = s.st.DecideDeviceAuth(id, action == "approve")
	case !isDevice && action == "approve":
		err = s.approveNode(id)
	case !isDevice && action == "reject":
		err = s.rejectNode(id)
	default:
		apierr.Write(w, apierr.NotFound, "unknown endpoint "+trunc(r.URL.Path, 80))
		return
	}
	if errors.Is(err, sql.ErrNoRows) {
		apierr.Write(w, apierr.NotFound, "nothing pending with id "+idStr)
		return
	}
	if err != nil {
		apierr.Write(w, apierr.Internal, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}
