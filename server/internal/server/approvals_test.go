// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
)

type pairAnswer struct {
	NodeToken, Name string
	Pending         bool
}

func pairWithCode(t *testing.T, e *env, name string) pairAnswer {
	t.Helper()
	r := e.do("POST", "/v1/admin/pairings", adminKey, []byte(`{"name":"`+name+`"}`))
	var pc struct{ Code string }
	_ = json.Unmarshal(r.body, &pc)
	r = e.do("POST", "/v1/nodes/pair", "", []byte(`{"code":"`+pc.Code+`","device":{"manufacturer":"TCL","model":"Smart TV Pro","soc":"mt5879"}}`))
	if r.status != 201 {
		t.Fatalf("pair: %d %s", r.status, r.body)
	}
	var a pairAnswer
	_ = json.Unmarshal(r.body, &a)
	return a
}

// waitFor polls cond until it holds. The budget is generous because CI runs these tests under -race on a small
// runner, where a background step (a webhook attempt behind the delivery loop's first pass) took over 5 s; a test
// that passes returns as soon as cond holds, so only a real failure waits the whole budget.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(waitForBudget); ; time.Sleep(10 * time.Millisecond) {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s (%s)", what, waitForBudget)
		}
	}
}

const waitForBudget = 20 * time.Second

func TestPendingNodeApproveAndReject(t *testing.T) {
	e := newEnv(t, trustSeedKeys) // the seed recipes: only trusted signers' recipes are pushed
	a := pairWithCode(t, e, "tv")
	if !a.Pending {
		t.Fatal("paired node not pending with requireNodeApproval on")
	}
	frames := make(chan int, 8)
	welcomed := make(chan protocol.Welcome, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = fakenode.Run(ctx, fakenode.Options{HubURL: e.ts.URL, Token: a.NodeToken, Device: tvDevice(),
			OnWelcome: func(w protocol.Welcome) { welcomed <- w },
			OnRecipes: func(rs protocol.Recipes) []protocol.RecipeStatus { frames <- len(rs.Recipes); return nil }})
	}()
	if w := <-welcomed; !w.Pending {
		t.Fatalf("welcome without pending: %+v", w)
	}
	waitFor(t, "pending node", func() bool { s := e.srv.Nodes().Snapshot(); return len(s) == 1 && s[0].Pending })
	client := e.key("mac", "client", nil, 0)
	if e.srv.Nodes().Has("stub-embed") || e.do("POST", "/v1/models/stub-embed/run", client, jpegBytes(t)).status != 404 {
		t.Fatal("pending node is routable")
	}
	if r := e.do("GET", "/v1/packages", a.NodeToken, nil); r.status != 403 || errCode(t, r) != "node_pending" {
		t.Fatalf("pending node fetched packages: %d", r.status)
	}
	select {
	case <-frames:
		t.Fatal("pending node got recipes")
	case <-time.After(200 * time.Millisecond):
	}
	r := e.do("GET", "/v1/admin/approvals", adminKey, nil)
	var list struct {
		Approvals []struct {
			KeyID          int64
			NodeName, IP   string
			Device, Source string
		}
	}
	_ = json.Unmarshal(r.body, &list)
	if len(list.Approvals) != 1 || list.Approvals[0].IP != "127.0.0.1" || !strings.Contains(list.Approvals[0].Device, "Smart TV Pro") || list.Approvals[0].Source != "code" {
		t.Fatalf("approvals: %s", r.body)
	}
	// The dashboard shows it, and approving there routes it at once and pushes its recipes.
	b := login(t, e)
	_, page, _ := b.get("/admin/nodes")
	if !strings.Contains(page, "Waiting for approval") || !strings.Contains(page, "connected (pending)") {
		t.Fatalf("nodes page:\n%s", page)
	}
	if st, _, _ := b.post("/admin/approvals/"+strconv.FormatInt(list.Approvals[0].KeyID, 10)+"/approve", url.Values{"csrf": {csrfOf(t, page)}}); st != 303 {
		t.Fatalf("approve: %d", st)
	}
	waitFor(t, "routable after approval", func() bool { return e.srv.Nodes().Has("stub-embed") })
	select {
	case n := <-frames:
		if n != 1 {
			t.Fatalf("recipes after approval: %d", n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no recipes after approval")
	}
	if r := e.do("POST", "/v1/models/stub-embed/run", client, jpegBytes(t)); r.status != 200 {
		t.Fatalf("run after approval: %d", r.status)
	}
	if r := e.do("POST", "/v1/admin/approvals/"+strconv.FormatInt(list.Approvals[0].KeyID, 10)+"/approve", adminKey, nil); r.status != 404 {
		t.Fatalf("second approval: %d", r.status)
	}

	// Reject: the key is revoked and the node can no longer connect.
	rej := pairWithCode(t, e, "rogue")
	_ = json.Unmarshal(e.do("GET", "/v1/admin/approvals", adminKey, nil).body, &list)
	if len(list.Approvals) != 1 || list.Approvals[0].NodeName != "rogue" {
		t.Fatalf("approvals: %+v", list)
	}
	if r := e.do("POST", "/v1/admin/approvals/"+strconv.FormatInt(list.Approvals[0].KeyID, 10)+"/reject", adminKey, nil); r.status != 200 {
		t.Fatalf("reject: %d", r.status)
	}
	if err := fakenode.Run(context.Background(), fakenode.Options{HubURL: e.ts.URL, Token: rej.NodeToken}); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("rejected node connected: %v", err)
	}
}

func TestApprovalOff(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.RequireNodeApproval = false })
	if a := pairWithCode(t, e, "tv"); a.Pending {
		t.Fatal("pending with requireNodeApproval off")
	}
}

type deviceStart struct {
	DeviceCode, UserCode, VerificationUrl string
	ExpiresIn, Interval                   int
}

func startDevice(t *testing.T, e *env) deviceStart {
	t.Helper()
	r := e.do("POST", "/v1/nodes/pair/device", "", []byte(`{"name":"Attic Pi","device":{"manufacturer":"Raspberry Pi","model":"5","soc":"BCM2712","os":"Linux 6.6"}}`))
	if r.status != 200 {
		t.Fatalf("device start: %d %s", r.status, r.body)
	}
	var d deviceStart
	_ = json.Unmarshal(r.body, &d)
	if len(d.DeviceCode) != 64 || len(d.UserCode) != 8 || d.VerificationUrl != e.ts.URL+"/admin/pair" || d.ExpiresIn != 900 || d.Interval != 5 {
		t.Fatalf("device start: %s", r.body)
	}
	return d
}

func poll(e *env, d deviceStart) resp {
	return e.do("POST", "/v1/nodes/pair/device/token", "", []byte(`{"deviceCode":"`+d.DeviceCode+`"}`))
}

func reqID(t *testing.T, e *env, userCode string) int64 {
	t.Helper()
	r := e.do("GET", "/v1/admin/device-auth?userCode="+userCode[:4]+"-"+strings.ToLower(userCode[4:]), adminKey, nil)
	var v struct {
		Request struct {
			ID          int64
			IP          string
			Fingerprint protocol.Device
		}
	}
	_ = json.Unmarshal(r.body, &v)
	if r.status != 200 || v.Request.Fingerprint.SoC != "BCM2712" || v.Request.IP != "127.0.0.1" {
		t.Fatalf("lookup: %d %s", r.status, r.body)
	}
	return v.Request.ID
}

func TestDeviceFlow(t *testing.T) {
	e := newEnv(t, nil)
	d := startDevice(t, e)
	if r := poll(e, d); r.status != 428 || errCode(t, r) != "authorization_pending" || r.header.Get("Retry-After") != "5" {
		t.Fatalf("first poll: %d %s", r.status, r.body)
	}
	r := poll(e, d) // immediately again: too fast
	if r.status != 429 || errCode(t, r) != "slow_down" || r.header.Get("Retry-After") != "10" {
		t.Fatalf("fast poll: %d %s %v", r.status, r.body, r.header)
	}
	id := reqID(t, e, d.UserCode)
	if r := e.do("POST", "/v1/admin/device-auth/"+strconv.FormatInt(id, 10)+"/approve", adminKey, nil); r.status != 200 {
		t.Fatalf("approve: %d", r.status)
	}
	e.st.ResetDevicePoll(id)
	r = poll(e, d)
	var a pairAnswer
	_ = json.Unmarshal(r.body, &a)
	if r.status != 200 || !strings.HasPrefix(a.NodeToken, "sk-aigw-") || a.Name != "Attic-Pi" || a.Pending {
		t.Fatalf("token: %d %s", r.status, r.body)
	}
	e.st.ResetDevicePoll(id)
	if r := poll(e, d); r.status != 403 || errCode(t, r) != "expired_token" {
		t.Fatalf("reused device code: %d %s", r.status, r.body)
	}
	// Approved in the device flow = approved node: it routes straight away.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = fakenode.Run(ctx, fakenode.Options{HubURL: e.ts.URL, Token: a.NodeToken}) }()
	waitFor(t, "device-flow node routable", func() bool { return e.srv.Nodes().Has("stub-embed") })

	// Denied.
	d2 := startDevice(t, e)
	id2 := reqID(t, e, d2.UserCode)
	if r := e.do("POST", "/v1/admin/device-auth/"+strconv.FormatInt(id2, 10)+"/deny", adminKey, nil); r.status != 200 {
		t.Fatalf("deny: %d", r.status)
	}
	if r := poll(e, d2); r.status != 403 || errCode(t, r) != "access_denied" {
		t.Fatalf("denied poll: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/v1/admin/device-auth/"+strconv.FormatInt(id2, 10)+"/approve", adminKey, nil); r.status != 404 {
		t.Fatalf("approve after deny: %d", r.status)
	}

	// Expired.
	d3 := startDevice(t, e)
	id3 := reqID(t, e, d3.UserCode)
	e.st.ExpireDeviceAuth(id3, time.Now().Add(-time.Second))
	if r := e.do("GET", "/v1/admin/device-auth?userCode="+d3.UserCode, adminKey, nil); r.status != 404 {
		t.Fatalf("expired lookup: %d", r.status)
	}
	if r := e.do("POST", "/v1/admin/device-auth/"+strconv.FormatInt(id3, 10)+"/approve", adminKey, nil); r.status != 404 {
		t.Fatalf("approve expired: %d", r.status)
	}
	if r := poll(e, d3); r.status != 403 || errCode(t, r) != "expired_token" {
		t.Fatalf("expired poll: %d", r.status)
	}
	if r := e.do("POST", "/v1/nodes/pair/device/token", "", []byte(`{"deviceCode":"`+strings.Repeat("ab", 32)+`"}`)); r.status != 403 {
		t.Fatalf("unknown device code: %d", r.status)
	}
	if r := e.do("POST", "/v1/nodes/pair/device/token", "", []byte(`{"deviceCode":"short"}`)); r.status != 400 {
		t.Fatalf("bad device code: %d", r.status)
	}
}

func TestDeviceFlowDashboardAndRateLimit(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.Pairing.AttemptsPer10Min = 2 })
	d := startDevice(t, e)
	b := login(t, e)
	st, page, _ := b.get("/admin/pair?code=" + d.UserCode)
	if st != 200 || !strings.Contains(page, `value="`+d.UserCode+`"`) {
		t.Fatalf("pair page: %d", st)
	}
	csrf := csrfOf(t, page)
	st, page, _ = b.post("/admin/pair", url.Values{"csrf": {csrf}, "code": {d.UserCode}})
	if st != 200 || !strings.Contains(page, "BCM2712") || !strings.Contains(page, "127.0.0.1") {
		t.Fatalf("lookup page: %d\n%s", st, page)
	}
	id := reqID(t, e, d.UserCode)
	if st, page, _ := b.post("/admin/pair/"+strconv.FormatInt(id, 10)+"/approve", url.Values{"csrf": {csrf}}); st != 200 || !strings.Contains(page, "Approved") {
		t.Fatalf("approve page: %d", st)
	}
	if st, _, _ := b.post("/admin/pair", url.Values{"csrf": {csrf}, "code": {"ZZZZZZZZ"}}); st != 404 {
		t.Fatalf("unknown code: %d", st)
	}
	// Starting requests shares the pairing limit per IP (2 per 10 min here).
	e.do("POST", "/v1/nodes/pair/device", "", []byte(`{}`))
	if r := e.do("POST", "/v1/nodes/pair/device", "", []byte(`{}`)); r.status != 429 {
		t.Fatalf("rate limit: %d", r.status)
	}
}

func TestApprovalFailsClosed(t *testing.T) {
	e := newEnv(t, nil)
	node := e.key("tv", "node", nil, 0) // admin-made: no approval row, approved
	if r := e.do("GET", "/v1/publishers", node, nil); r.status != 200 {
		t.Fatalf("admin-made node key: %d", r.status)
	}
	r := e.do("POST", "/v1/admin/pairings", adminKey, nil)
	var pc struct{ Code string }
	_ = json.Unmarshal(r.body, &pc)
	if _, err := e.st.DB().Exec(`DROP TABLE node_approvals`); err != nil {
		t.Fatal(err)
	}
	if r := e.do("GET", "/v1/publishers", node, nil); r.status != 503 {
		t.Fatalf("unreadable approval must fail closed: %d", r.status)
	}
	if r := e.do("GET", "/v1/nodes/connect", node, nil, "Upgrade", "websocket"); r.status != 503 {
		t.Fatalf("connect with unreadable approval: %d", r.status)
	}
	// Pairing cannot record the approval: the transaction rolls back, so no key is left (let alone approved).
	if r := e.do("POST", "/v1/nodes/pair", "", []byte(`{"code":"`+pc.Code+`","name":"x"}`)); r.status != 503 {
		t.Fatalf("pair without approval table: %d %s", r.status, r.body)
	}
	keys, _ := e.st.ListKeys(true)
	for _, k := range keys {
		if k.Name == "x" {
			t.Fatalf("paired key without approval row left behind: %+v", k)
		}
	}
}

func TestPairingStatusEndpoint(t *testing.T) {
	e := newEnv(t, nil)
	r := e.do("POST", "/v1/admin/pairings", adminKey, []byte(`{"name":"tv"}`))
	var pc struct {
		ID   int64
		Code string
	}
	_ = json.Unmarshal(r.body, &pc)
	path := "/v1/admin/pairings/" + strconv.FormatInt(pc.ID, 10)
	if r := e.do("GET", path, adminKey, nil); r.status != 200 || r.json(t)["status"] != "live" || strings.Contains(string(r.body), pc.Code) {
		t.Fatalf("live: %d %s", r.status, r.body)
	}
	e.do("POST", "/v1/nodes/pair", "", []byte(`{"code":"`+pc.Code+`","device":{"manufacturer":"TCL","model":"Smart TV Pro","soc":"mt5879","abi":"armeabi-v7a"}}`))
	r = e.do("GET", path, adminKey, nil)
	m := r.json(t)
	fp, _ := m["deviceFingerprint"].(map[string]any)
	keys, _ := e.st.ListKeys(false)
	if m["status"] != "redeemed" || m["approval"] != "pending" || fp["soc"] != "mt5879" || int64(m["redeemedKeyId"].(float64)) != keys[len(keys)-1].ID {
		t.Fatalf("redeemed: %s", r.body)
	}
	if r := e.do("GET", "/v1/admin/pairings/999", adminKey, nil); r.status != 404 {
		t.Fatalf("unknown: %d", r.status)
	}
}
