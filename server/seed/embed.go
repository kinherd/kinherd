// Package seed embeds what a new hub starts with: registry.json (measured compatibility results), the signed device
// recipes in recipes/*.yaml, and the publisher public keys that may sign them (keys/*.pub): the DEV key
// (keys/dev-publisher.pub) and, during and after a key rotation, the project's release key next to it.
//
// The DEV key is for development only: its private half is not in the repository (scripts/sign-seeds.sh keeps it
// in tools/secrets/, which git ignores). Production hubs and nodes should trust a real publisher key whose private
// half lives offline, and set trust.devKey: false (docs/RECIPES.md, "Keys").
package seed

import (
	"embed"
	"io/fs"
	"strings"
)

// Registry is the content of seed/registry.json.
//
//go:embed registry.json
var Registry []byte

// Recipes holds recipes/*.yaml.
//
//go:embed recipes/*.yaml
var Recipes embed.FS

// DevPublisherKey is the DEV publisher public key (base64) that signs the seeded recipes.
//
//go:embed keys/dev-publisher.pub
var DevPublisherKey string

// keys holds keys/*.pub.
//
//go:embed keys/*.pub
var keys embed.FS

// SeedKeys returns the publisher public keys (base64, one per keys/*.pub, in file name order) whose signatures the
// hub accepts on the seeded recipes. A recipe signed by any of them is seeded; the hub's own trust settings and
// the nodes' trusted keys are separate and unaffected.
func SeedKeys() []string {
	files, _ := fs.Glob(keys, "keys/*.pub")
	out := make([]string, 0, len(files))
	for _, f := range files {
		if b, err := fs.ReadFile(keys, f); err == nil {
			if k := strings.TrimSpace(string(b)); k != "" {
				out = append(out, k)
			}
		}
	}
	return out
}
