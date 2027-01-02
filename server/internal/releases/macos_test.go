// SPDX-License-Identifier: Apache-2.0

package releases

import (
	"crypto/ed25519"
	"encoding/json"
	"regexp"
	"slices"
	"testing"

	"kinherd.dev/hub/server/internal/signing"
)

func TestMacNodeNames(t *testing.T) {
	for name, want := range map[string]string{"kinherd-node-darwin-arm64": "darwin-arm64", "kinherd-node-darwin-amd64": "darwin-amd64", "kinherd-node-linux-arm64": "linux-arm64"} {
		if a, err := Classify(name); err != nil || a.Kind != "node" || a.Platform != want {
			t.Errorf("%s: %+v %v", name, a, err)
		}
	}
	if a, err := Classify("kinherd-node-windows-amd64"); err == nil {
		t.Errorf("a system no release has: %+v", a)
	}
}

// Hubs, nodes and apps that are out there read the next release with the code they have. These are their rules (the hub's
// of December 2026, which refuses what it does not know; the node and the app 0.3.7 ask for less): never widen them
// with the code.
func TestReleaseForReadersOutThere(t *testing.T) {
	_, key, _ := signing.GenerateKey()
	_, files := SignedFixture(t, key, []ed25519.PrivateKey{key}, "node-v0.4.0", "0.4.0")
	top := []string{"type", "schema", "channel", "release", "version", "publishedAt", "artifacts", "notes", "signature"}
	fields := []string{"name", "platform", "kind", "url", "sha256", "size", "minVersion", "versionCode", "buildType"}
	kinds := []string{"node", "tflite", "apk", "installer", "cli", "checksums", "signature"}
	platform := regexp.MustCompile(`^(linux|darwin|android)-[a-z0-9]{1,16}$`)
	name := regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	sumsLine := regexp.MustCompile(`(?m)^[0-9a-f]{64} [ *]([A-Za-z0-9][A-Za-z0-9._-]{0,127})$`)

	var doc map[string]json.RawMessage
	if err := json.Unmarshal(files[ManifestName], &doc); err != nil {
		t.Fatal(err)
	}
	for k := range doc {
		if !slices.Contains(top, k) {
			t.Errorf("release.json: field %q", k)
		}
	}
	var arts []map[string]any
	if err := json.Unmarshal(doc["artifacts"], &arts); err != nil || len(arts) > 64 {
		t.Fatalf("%d artifacts, %v", len(arts), err)
	}
	var listed, nodes []string
	for _, a := range arts {
		n, _ := a["name"].(string)
		kind, _ := a["kind"].(string)
		p, _ := a["platform"].(string)
		for k := range a {
			if !slices.Contains(fields, k) {
				t.Errorf("%s: field %q", n, k)
			}
		}
		if !name.MatchString(n) || !slices.Contains(kinds, kind) || p != "" && !platform.MatchString(p) || a["url"] != "/downloads/node-v0.4.0/"+n {
			t.Errorf("refused: %v", a)
		}
		if kind == "node" {
			nodes = append(nodes, p+" "+n) // a node takes the first file of its platform
		}
		if n != SumsName && n != SumsSigName {
			listed = append(listed, n)
		}
	}
	if want := []string{"darwin-amd64 kinherd-node-darwin-amd64", "darwin-arm64 kinherd-node-darwin-arm64", "linux-amd64 kinherd-node-linux-amd64"}; !slices.Equal(nodes, want) {
		t.Errorf("nodes: %v", nodes)
	}
	var inSums []string
	for _, m := range sumsLine.FindAllStringSubmatch(string(files[SumsName]), -1) {
		inSums = append(inSums, m[1])
	}
	slices.Sort(listed)
	slices.Sort(inSums)
	if !slices.Equal(listed, inSums) {
		t.Errorf("SHA256SUMS lists %v, release.json %v", inSums, listed)
	}
}
