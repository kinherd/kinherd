// Package seed embeds what a new hub starts with: registry.json (measured compatibility results), the signed device
// recipes in recipes/*.yaml, and the DEV publisher public key that signed them (keys/dev-publisher.pub).
//
// The DEV key is for development only: its private half is not in the repository (scripts/sign-seeds.sh keeps it
// in tools/secrets/, which git ignores). Production hubs and nodes should trust a real publisher key whose private
// half lives offline, and set trust.devKey: false (docs/RECIPES.md, "Keys").
package seed

import (
	"embed"
	_ "embed"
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
