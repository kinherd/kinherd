// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strconv"
	"strings"

	"kinherd.dev/hub/server/internal/store"
)

// KindOperator is the principal kind of an operator key: a credential for part of the admin API only, given to a
// service that manages accounts for the operator (an invite front end, a billing job) so that it does not need the
// full admin key. Its scopes name what it may do (OperatorScopes); every other request is refused.
const KindOperator = "operator"

// Operator scopes and the admin API requests each one allows ({id} is a positive number).
var OperatorScopes = map[string][]operatorRoute{
	"accounts:read":    {{http.MethodGet, "/v1/admin/accounts"}},
	"accounts:invites": {{http.MethodGet, "/v1/admin/accounts/invites"}, {http.MethodPost, "/v1/admin/accounts/invites"}, {http.MethodDelete, "/v1/admin/accounts/invites/{id}"}},
	"accounts:limits":  {{http.MethodPut, "/v1/admin/accounts/{id}/limits"}},
	"accounts:disable": {{http.MethodPost, "/v1/admin/accounts/{id}/disable"}},
	"accounts:enable":  {{http.MethodPost, "/v1/admin/accounts/{id}/enable"}},
	"events:read":      {{http.MethodGet, "/v1/admin/events"}},
	"usage:read":       {{http.MethodGet, "/v1/admin/usage"}},
	// The credits ledger (docs/CREDITS.md): a billing service reads and mirrors it, pushes prices, grants and
	// corrects; a canary prober reports probe results.
	"credits:read": {{http.MethodGet, "/v1/admin/credits"}, {http.MethodGet, "/v1/admin/credits/prices"},
		{http.MethodGet, "/v1/admin/credits/entries"}, {http.MethodGet, "/v1/admin/credits/balances"},
		{http.MethodGet, "/v1/admin/credits/freezes"}, {http.MethodGet, "/v1/admin/credits/canary"}},
	"credits:prices": {{http.MethodPut, "/v1/admin/credits/prices"}},
	"credits:write": {{http.MethodPost, "/v1/admin/credits/grants"}, {http.MethodPost, "/v1/admin/credits/adjustments"},
		{http.MethodPost, "/v1/admin/credits/reversals"}, {http.MethodPost, "/v1/admin/credits/freezes"},
		{http.MethodPost, "/v1/admin/credits/freezes/{id}/lift"}},
	"credits:canary": {{http.MethodPost, "/v1/admin/credits/canary"}},
}

type operatorRoute struct{ method, pattern string }

// OperatorKey is one configured operator key.
type OperatorKey struct {
	Name   string
	Key    string
	Scopes []string
}

type operatorDigest struct {
	name   string
	digest []byte
	scopes []string
}

// SetOperatorKeys replaces the operator keys (config operatorKeys). Keys are kept as SHA-256 digests only.
func (a *Authenticator) SetOperatorKeys(keys []OperatorKey) {
	out := make([]operatorDigest, 0, len(keys))
	for _, k := range keys {
		if k.Key == "" {
			continue
		}
		d := sha256.Sum256([]byte(k.Key))
		out = append(out, operatorDigest{name: k.Name, digest: d[:], scopes: append([]string(nil), k.Scopes...)})
	}
	a.mu.Lock()
	a.operators = out
	a.mu.Unlock()
}

// operator returns the principal of an operator key, or nil. Every configured key is compared, in constant time.
func (a *Authenticator) operator(secret string) *Principal {
	a.mu.Lock()
	ops := a.operators
	a.mu.Unlock()
	if len(ops) == 0 {
		return nil
	}
	d := sha256.Sum256([]byte(secret))
	var found *operatorDigest
	for i := range ops {
		if subtle.ConstantTimeCompare(d[:], ops[i].digest) == 1 && found == nil {
			found = &ops[i]
		}
	}
	if found == nil {
		return nil
	}
	return &Principal{Name: "operator:" + found.name, Kind: KindOperator, Scopes: append([]string(nil), found.scopes...),
		Owner: store.HomeOwner, Routing: store.RoutingBalanced}
}

// OperatorAllows reports whether an operator key with scopes may make this request. path is the request path; a
// trailing slash is ignored, any other variation (an empty segment, a non-numeric id) is not allowed.
func OperatorAllows(scopes []string, method, path string) bool {
	path = strings.TrimSuffix(path, "/")
	for _, s := range scopes {
		for _, rt := range OperatorScopes[s] {
			if rt.method == method && routeMatch(rt.pattern, path) {
				return true
			}
		}
	}
	return false
}

func routeMatch(pattern, path string) bool {
	ps, xs := strings.Split(pattern, "/"), strings.Split(path, "/")
	if len(ps) != len(xs) {
		return false
	}
	for i := range ps {
		if ps[i] == "{id}" {
			if n, err := strconv.ParseInt(xs[i], 10, 64); err != nil || n < 1 || strconv.FormatInt(n, 10) != xs[i] {
				return false
			}
			continue
		}
		if ps[i] != xs[i] {
			return false
		}
	}
	return true
}

// IsOperatorScope reports whether s is a known operator scope.
func IsOperatorScope(s string) bool { _, ok := OperatorScopes[s]; return ok }
