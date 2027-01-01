// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/clientip"
	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/internal/webhook"
)

var opKey = strings.Repeat("o", 40)

func operatorEnv(t *testing.T, mut func(*config.Config)) *env {
	return accountEnv(t, func(c *config.Config) {
		c.OperatorKeys = []config.OperatorKey{{Name: "signup", Key: opKey,
			Scopes: []string{"accounts:read", "accounts:invites", "accounts:limits", "accounts:disable", "events:read"}}}
		if mut != nil {
			mut(c)
		}
	})
}

// An operator key reaches exactly the admin requests its scopes name and nothing else on the hub.
func TestOperatorKeyScopes(t *testing.T) {
	e := operatorEnv(t, nil)
	alice := e.mkAccount("alice")
	for _, c := range []struct {
		method, path, body string
		want               int
	}{
		{"GET", "/v1/admin/events", "", 200},
		{"GET", "/v1/admin/accounts", "", 200},
		{"GET", "/v1/admin/accounts/invites", "", 200},
		{"POST", "/v1/admin/accounts/invites", `{"days":1,"handle":"bob"}`, 201},
		{"PUT", ownerPath(alice, "/limits"), `{"maxKeys":2,"maxNodes":2,"ratePerMin":60,"dailyQuota":100}`, 200},
		{"POST", ownerPath(alice, "/disable"), `{}`, 200},
		{"POST", ownerPath(alice, "/enable"), `{}`, 403},
		{"GET", ownerPath(alice, "/export"), "", 403},
		{"POST", ownerPath(alice, "/enrolment"), `{}`, 403},
		{"DELETE", ownerPath(alice, ""), "", 403},
		{"POST", "/v1/admin/import", `{}`, 403},
		{"GET", "/v1/admin/keys", "", 403},
		{"POST", "/v1/admin/keys", `{"name":"x","kind":"client"}`, 403},
		{"GET", "/v1/admin/accounts/policy", "", 403},
		{"GET", "/v1/admin/usage", "", 403},
		{"GET", "/v1/nodes", "", 403},
		{"GET", "/v1/models", "", 403},
		{"GET", "/v1/registry/devices", "", 403},
	} {
		var body []byte
		if c.body != "" {
			body = []byte(c.body)
		}
		if r := e.do(c.method, c.path, opKey, body); r.status != c.want {
			t.Errorf("%s %s: %d %s, want %d", c.method, c.path, r.status, r.body, c.want)
		}
	}
	// The audit log names the operator key.
	waitFor(t, "the audit log names operator:signup", func() bool {
		es, _, err := e.st.AuditPage(100, 0, "operator:signup", "")
		return err == nil && len(es) > 0
	})
	// The dashboard does not take an operator key.
	if e.srv.auth.IsAdminKey(opKey) {
		t.Fatal("operator key accepted as the admin key")
	}
}

// config's list of scopes matches auth's.
func TestOperatorScopesInStep(t *testing.T) {
	for s := range auth.OperatorScopes {
		c := config.Default()
		c.OperatorKeys = []config.OperatorKey{{Name: "x", KeyFile: writeTemp(t, opKey), Scopes: []string{s}}}
		if err := c.Validate(func(string) string { return "" }); err != nil && strings.Contains(err.Error(), "unknown scope") {
			t.Errorf("scope %s unknown to config: %v", s, err)
		}
	}
}

func writeTemp(t *testing.T, v string) string {
	t.Helper()
	p := t.TempDir() + "/k"
	if err := os.WriteFile(p, []byte(v), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// admin.allowFrom: the admin key and operator keys work only from the listed networks; elsewhere they are refused
// like wrong keys and the dashboard is 404.
func TestAdminAllowFrom(t *testing.T) {
	e := operatorEnv(t, func(c *config.Config) {
		c.Admin.AllowPrefixes = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/28")}
	})
	inside, outside := []string{"X-Forwarded-For", "10.0.0.2"}, []string{"X-Forwarded-For", "203.0.113.9"}
	for _, k := range []string{adminKey, opKey} {
		if r := e.do("GET", "/v1/admin/events", k, nil, inside...); r.status != 200 {
			t.Errorf("inside: %d %s", r.status, r.body)
		}
		if r := e.do("GET", "/v1/admin/events", k, nil, outside...); r.status != 401 {
			t.Errorf("outside: %d %s", r.status, r.body)
		}
	}
	if r := e.do("GET", "/v1/nodes", adminKey, nil, outside...); r.status != 401 {
		t.Errorf("admin key on /v1/nodes from outside: %d", r.status)
	}
	if r := e.do("GET", "/admin/login", "", nil, outside...); r.status != 404 {
		t.Errorf("dashboard from outside: %d", r.status)
	}
	if r := e.do("GET", "/admin/login", "", nil, inside...); r.status != 200 {
		t.Errorf("dashboard from inside: %d", r.status)
	}
	// Account keys are not affected.
	client := e.key("c", store.KindClient, nil, 0)
	if r := e.do("GET", "/v1/models", client, nil, outside...); r.status != 200 {
		t.Errorf("client key from outside: %d %s", r.status, r.body)
	}
}

// Hosted mode never marks a request as coming from the owner's LAN, whatever its address.
func TestHostedNeverLAN(t *testing.T) {
	for _, hosted := range []bool{false, true} {
		s := &Server{cfg: config.Config{Hosted: hosted}}
		var lan bool
		h := s.wrapWith(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { lan = info(r).lan }), clientip.New(nil, nil))
		req := httptest.NewRequest("GET", "/healthz", nil).WithContext(context.Background())
		req.RemoteAddr = "192.168.1.5:4000"
		h.ServeHTTP(httptest.NewRecorder(), req)
		if lan == hosted {
			t.Errorf("hosted=%v: lan=%v", hosted, lan)
		}
	}
}

// Every response over https carries HSTS when the public base is https; plain http responses do not.
func TestHSTSOnEveryHTTPSResponse(t *testing.T) {
	e := accountEnv(t, nil)
	for _, p := range []string{"/readyz", "/v1/models", "/account/signin"} {
		r := e.do("GET", p, "", nil, "X-Forwarded-Proto", "https")
		if r.header.Get("Strict-Transport-Security") != "max-age=31536000" {
			t.Errorf("%s over https: %q", p, r.header.Get("Strict-Transport-Security"))
		}
	}
	if r := e.do("GET", "/readyz", "", nil, "X-Forwarded-Proto", "http"); r.header.Get("Strict-Transport-Security") != "" {
		t.Errorf("plain http: %q", r.header.Get("Strict-Transport-Security"))
	}
	e2 := newEnv(t, func(c *config.Config) { c.PublicBase = "http://hub.lan:8080" })
	if r := e2.do("GET", "/readyz", "", nil, "X-Forwarded-Proto", "https"); r.header.Get("Strict-Transport-Security") != "" {
		t.Errorf("http public base: %q", r.header.Get("Strict-Transport-Security"))
	}
}

// events.webhook.allowPrivate delivers to the operator's receiver on a private address, while an account's
// alert webhook to a private address is still refused.
func TestEventsWebhookAllowPrivateOnly(t *testing.T) {
	sink := &eventSink{}
	hook := httptest.NewServer(sink)
	defer hook.Close()
	e := newEnv(t, func(c *config.Config) {
		c.Events.Webhook = config.EventsWebhook{URL: hook.URL + "/hooks", Secret: testWebhookKey, AllowPrivate: true}
	})
	if e.cfg.Alerts.AllowPrivateWebhooks {
		t.Fatal("alerts switch on")
	}
	e.srv.emit("", EventAccountEnabled, 2, accountData{Account: 1})
	waitFor(t, "delivered to 127.0.0.1", func() bool { evs := outbox(t, e.st); return len(evs) == 1 && evs[0].State() == store.EventDelivered })
	if err := webhook.Validate(context.Background(), hook.URL+"/alert", e.srv.cfg.Alerts.AllowPrivateWebhooks); err == nil {
		t.Fatal("an alert webhook on 127.0.0.1 was accepted")
	}
	if _, err := webhook.Client(e.srv.cfg.Alerts.AllowPrivateWebhooks).Get(hook.URL + "/alert"); err == nil {
		t.Fatal("the alert client connected to 127.0.0.1")
	}
}
