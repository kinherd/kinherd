// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// useHub points the commands at a hub played by h.
func useHub(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	t.Setenv("AIGW_HUB", ts.URL)
	t.Setenv("AIGW_ADMIN_KEY", strings.Repeat("k", 40))
	t.Setenv("AIGW_ADMIN_KEY_FILE", "")
	return ts
}

// A redirect is an error for reads and writes: the key reaches no other address and nothing looks done.
func TestHubRedirectIsRefused(t *testing.T) {
	var got []string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.Header.Get("Authorization"))
		fmt.Fprint(w, "{}")
	}))
	defer other.Close()
	file := filepath.Join(t.TempDir(), "update.json")
	if err := os.WriteFile(file, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, code := range []int{301, 302, 303, 307, 308} {
		useHub(t, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, other.URL+r.URL.Path, code) })
		for _, args := range [][]string{{"trust", "list"}, {"trust", "push", file}, {"export", "-owner", "2"}} {
			if out, err := aigw(t, args...); err == nil || !strings.Contains(err.Error(), "redirects to "+other.URL+": give the hub's own address with -hub") {
				t.Errorf("%d %v: %v %s", code, args, err, out)
			}
		}
	}
	if len(got) > 0 {
		t.Errorf("the other address was asked: %q", got)
	}
}

func TestHubErrorText(t *testing.T) {
	for body, want := range map[string]string{
		`{"error":{"code":"not_found","message":"no such account"}}`: "hub: HTTP 404 not_found: no such account",
		"gateway page\n": "hub: HTTP 404: gateway page",
	} {
		useHub(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404); fmt.Fprint(w, body) })
		for _, args := range [][]string{{"trust", "list"}, {"export", "-owner", "9"}} {
			if _, err := aigw(t, args...); err == nil || err.Error() != want {
				t.Errorf("%v: %v, want %s", args, err, want)
			}
		}
	}
}

func TestImportKeepLimits(t *testing.T) {
	var query string
	useHub(t, func(w http.ResponseWriter, r *http.Request) { query = r.URL.RawQuery; fmt.Fprint(w, "{}") })
	file := filepath.Join(t.TempDir(), "a.json")
	if err := os.WriteFile(file, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	for want, args := range map[string][]string{"": {"import", file}, "keepLimits=1": {"import", "-keep-limits", file}} {
		if _, err := aigw(t, args...); err != nil || query != want {
			t.Errorf("%v: %v, query %q, want %q", args, err, query, want)
		}
	}
}

// The text of a hub's error is printed without what a terminal would obey.
func TestHubErrorIsPrintedPlain(t *testing.T) {
	useHub(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
		fmt.Fprint(w, `{"error":{"code":"not_found","message":"no\u001b[2J\u001b]0;x\u0007 such\r\b \u009b1mKonto für Zoë\nline 2"}}`)
	})
	t.Setenv("AIGW_KEY", strings.Repeat("k", 40))
	t.Setenv("AIGW_KEY_FILE", "")
	for _, args := range [][]string{{"trust", "list"}, {"proxy"}} {
		_, err := aigw(t, args...)
		if err == nil {
			t.Fatalf("%v: no error", args)
		}
		var b strings.Builder
		if printError(&b, err); b.String() != "kinherd: hub: HTTP 404 not_found: no[2J]0;x such 1mKonto für Zoë\nline 2\n" {
			t.Errorf("%v: printed %q", args, b.String())
		}
	}
}
