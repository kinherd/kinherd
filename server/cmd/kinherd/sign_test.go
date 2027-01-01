// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The publisher sees before the upload what the hub would refuse there, and the file stays as it was.
func TestSignChecksAsTheHubDoes(t *testing.T) {
	dir := t.TempDir()
	if _, err := aigw(t, "keygen", "-out", dir, "-name", "pub"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ name, doc, want string }{
		{"recipe.yaml", recipeYAML + "models: [{id: m, version: 1.10}]\n", "models[0].version: write it in quotes"},
	} {
		f := filepath.Join(dir, c.name)
		if err := os.WriteFile(f, []byte(c.doc), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := aigw(t, "sign", "-key", filepath.Join(dir, "pub.key"), f); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
		if b, _ := os.ReadFile(f); string(b) != c.doc {
			t.Errorf("%s changed:\n%s", c.name, b)
		}
	}
}
