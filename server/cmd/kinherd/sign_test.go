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
	if err := os.WriteFile(filepath.Join(dir, "m.tflite"), []byte("weights"), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest := `{"schema":1,"id":"m","version":"1","task":"image-embedding","file":"m.tflite","sha256":"` + strings.Repeat("0", 64) + `","runtime":"litert",
		"accelerators":["cpu"],"memoryMB":40,"input":{"kind":"image","size":224,"preprocess":"center-crop","layout":"NHWC","dtype":"uint8"},
		"output":{"kind":"embedding","dim":768}`
	for _, c := range []struct{ name, doc, want string }{
		{"recipe.yaml", recipeYAML + "models: [{id: m, version: 1.10}]\n", "models[0].version: write it in quotes"},
		{"manifest.json", `{"schema":1,"id":"m","version":"1","file":"m.tflite","sha256":""}`, "sha256: 64 lowercase hex characters"},
		{"manifest.json", manifest + `}`, "m.tflite has sha256"},
		{"manifest.json", manifest + `,"colour":"red"}`, "colour: unknown"},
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
