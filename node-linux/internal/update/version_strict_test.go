// SPDX-License-Identifier: Apache-2.0

package update

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"kinherd.dev/hub/node-linux/internal/trust"
)

// The node accepts exactly the manifest versions the hub accepts (server/internal/releases versionRe): before, the
// node parsed with strconv.Atoi and so also took "+1.2.3", "01.2.3", "v1.2.3" and an empty pre-release "1.2.3-",
// which then compared equal to "1.2.3".
var (
	hubAccepts = []string{"0.0.0", "0.3.8", "1.2.3", "10.20.30", "999999.0.1", "1.2.3-rc.1", "1.2.3-0", "1.2.3-a-b.c",
		"1.2.3-" + "abcdefghijklmnopqrstuvwxyz012345"}
	hubRefuses = []string{"", "x", "1.2", "1.2.3.4", "+1.2.3", "1.+2.3", "1.2.+3", "-1.2.3", "01.2.3", "1.02.3", "1.2.03",
		"v1.2.3", "V1.2.3", "1.2.3-", "1.2.3-rc_1", "1.2.3+build", " 1.2.3", "1.2.3 ", "1.2.3\n", "1000000.0.0",
		"1.2.3-" + "abcdefghijklmnopqrstuvwxyz0123456", "１.2.3", "1.2.3-rc.1\x00"}
)

func TestValidVersionMatchesHub(t *testing.T) {
	for _, v := range hubAccepts {
		if !validVersion(v) {
			t.Errorf("node refuses %q, which the hub accepts", v)
		}
	}
	for _, v := range hubRefuses {
		if validVersion(v) {
			t.Errorf("node accepts %q, which the hub refuses", v)
		}
	}
}

// The pattern is the hub's, character for character.
func TestVersionPatternIsTheHubs(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "..", "server", "internal", "releases", "manifest.go"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile("versionRe +?= regexp.MustCompile\\(`([^`]+)`\\)").FindSubmatch(src)
	if m == nil {
		t.Fatal("versionRe not found in the hub's releases/manifest.go")
	}
	if got := versionRe.String(); got != string(m[1]) {
		t.Fatalf("node versionRe %s\n hub versionRe %s", got, m[1])
	}
}

// A signed manifest whose version or an artifact's minVersion the hub would refuse is refused by Verify.
func TestVerifyRefusesVersionsTheHubRefuses(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	keys, err := trust.NewKeyring([]trust.Key{{PublicKey: base64.StdEncoding.EncodeToString(pub)}})
	if err != nil {
		t.Fatal(err)
	}
	doc := func(version, minVersion string) []byte {
		art := map[string]any{"name": "kinherd-node-linux-amd64", "kind": "node", "platform": "linux-amd64",
			"url": "/downloads/node-v0.2.0/kinherd-node-linux-amd64", "sha256": sum([]byte("x")), "size": 1}
		if minVersion != "" {
			art["minVersion"] = minVersion
		}
		return sign(t, priv, map[string]any{"type": "update", "schema": 1, "channel": "stable", "release": "node-v0.2.0",
			"version": version, "publishedAt": "2026-11-19T12:00:00Z", "artifacts": []any{art}})
	}
	if _, err := Verify(doc("0.2.0", "0.1.5"), keys); err != nil {
		t.Fatalf("good manifest: %v", err)
	}
	for _, v := range hubRefuses {
		if _, err := Verify(doc(v, ""), keys); !errors.Is(err, ErrInvalid) {
			t.Errorf("version %q: %v, want ErrInvalid", v, err)
		}
		if v == "" {
			continue // an empty minVersion means none
		}
		if _, err := Verify(doc("0.2.0", v), keys); !errors.Is(err, ErrInvalid) {
			t.Errorf("minVersion %q: %v, want ErrInvalid", v, err)
		}
	}
}

// F3: an empty pre-release or a signed part does not parse, so it sorts before every release instead of comparing
// equal to one. The lenient forms the node's own version may use ("v" prefix, leading zeros) still parse. The node
// (internal/update) and the hub (internal/releases) share this table.
func TestCompareLooseForms(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"1.2.3-", "1.2.3", -1}, {"1.2.3-", "0.0.0", -1}, {"+1.2.3", "0.0.0", -1}, {"1.+2.3", "0.0.0", -1},
		{"1.2.+3", "0.0.0", -1}, {"1.-0.3", "0.0.0", -1}, {"1..3", "0.0.0", -1}, {"0.0.0", "1.2.3-", 1},
		{"v1.2.3", "1.2.3", 0}, {"01.2.3", "1.2.3", 0}, {"1.2.3-rc.1", "1.2.3", -1}, {"1.2.3-0", "1.2.3-", 1},
	} {
		if got := Compare(c.a, c.b); got != c.want {
			t.Errorf("Compare(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}
