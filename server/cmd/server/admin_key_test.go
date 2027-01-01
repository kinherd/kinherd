// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/config"
)

// startWarnings loads the configuration like main and returns the admin key with the warnings of the start.
func startWarnings(t *testing.T, yaml string, env map[string]string) (string, []map[string]any) {
	t.Helper()
	path := ""
	if yaml != "" {
		path = filepath.Join(t.TempDir(), "hub.yaml")
		if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	get := func(k string) string { return env[k] }
	cfg, err := config.Load(path, get)
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&log, nil)))
	defer slog.SetDefault(old)
	warnAdminKey(cfg, get)
	var out []map[string]any
	for line := range strings.Lines(log.String()) {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatal(err)
		}
		out = append(out, m)
	}
	return cfg.AdminKey, out
}

func TestAdminKeyFileWarning(t *testing.T) {
	dir := t.TempDir()
	key := strings.Repeat("k", 40)
	file := func(name, content string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, c := range []struct{ name, file, reason string }{
		{"empty", file("empty", "", 0o600), "empty"},
		{"white space", file("blank", " \n\n", 0o600), "empty"},
		{"not readable", file("locked", key, 0), "permission denied"},
		{"missing", filepath.Join(dir, "gone"), "no such file"},
		{"a folder", dir, "is a directory"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.name == "not readable" && os.Geteuid() == 0 {
				t.Skip("root reads every file")
			}
			for yaml, want := range map[string]string{"": "", "adminKey: " + key: key} {
				got, warned := startWarnings(t, yaml, map[string]string{"AIGW_ADMIN_KEY_FILE": c.file})
				if got != want { // the hub starts as before
					t.Errorf("admin key %q, want %q", got, want)
				}
				if len(warned) != 1 {
					t.Fatalf("%d warnings: %v", len(warned), warned)
				}
				reason, _ := warned[0]["reason"].(string)
				if warned[0]["level"] != "WARN" || warned[0]["file"] != c.file || !strings.Contains(reason, c.reason) {
					t.Errorf("warning %v, want file %s and reason %q", warned[0], c.file, c.reason)
				}
			}
		})
	}
	good := file("good", key+"\n", 0o600)
	if got, warned := startWarnings(t, "", map[string]string{"AIGW_ADMIN_KEY_FILE": good}); got != key || warned != nil {
		t.Errorf("a good file: %q, %v", got, warned)
	}
	// the variable itself wins, and the file is not looked at
	if got, warned := startWarnings(t, "", map[string]string{"AIGW_ADMIN_KEY": key, "AIGW_ADMIN_KEY_FILE": filepath.Join(dir, "gone")}); got != key || warned != nil {
		t.Errorf("key and file: %q, %v", got, warned)
	}
	if got, warned := startWarnings(t, "", nil); got != "" || len(warned) != 1 || warned[0]["file"] != nil {
		t.Errorf("neither: %q, %v", got, warned)
	}
}
