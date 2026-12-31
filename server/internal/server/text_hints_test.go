// SPDX-License-Identifier: Apache-2.0

package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A user who asks for a model the key cannot reach is told what to do next, not only what failed.
func TestUnknownModelSaysWhatToDo(t *testing.T) {
	e := newEnv(t, nil)
	key := e.key("client", "client", []string{"*"}, 0)
	const hint = "GET /v1/models"

	chat := []byte(`{"model":"no-such-model","messages":[{"role":"user","content":"hi"}]}`)
	if r := e.do("POST", "/openai/v1/chat/completions", key, chat); r.status != 404 || !strings.Contains(string(r.body), hint) {
		t.Fatalf("chat 404 without a hint: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/v1/models/no-such-model/run", key, []byte("x")); r.status != 404 || !strings.Contains(string(r.body), hint) {
		t.Fatalf("run 404 without a hint: %d %s", r.status, r.body)
	}
}

// The empty states of the admin pages say what happens next, and the keys form says what a blank scope means.
func TestAdminHintTexts(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join("web", "templates", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	checks := map[string]string{
		"keys.html":     "Blank means every model (*)",
		"earnings.html": "the marketplace is off by default",
		"waitlist.html": "use the CSV link above",
	}
	for name, want := range checks {
		if !strings.Contains(read(name), want) {
			t.Errorf("%s: missing %q", name, want)
		}
	}
}
