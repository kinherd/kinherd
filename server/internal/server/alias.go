// SPDX-License-Identifier: Apache-2.0

package server

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Seller aliases (docs/E2E.md §3 "Seller alias", docs/CREDITS.md "Seller privacy"). A node's name on a hosted hub
// is "<account>.<device>", so it must never reach another account. Buyers know another account's device only by an
// opaque alias: an HMAC of the node's key id and name under a random per-hub secret. It is stable for as long as
// the node keeps its key and name (pins and the node's own binding stay valid) and says nothing about the seller.
// Routing never needs it: a sealed request is routed by its job key id.

// aliasMetaKey is the meta row holding the hub's alias secret (hex, 32 bytes). Created on first use.
const aliasMetaKey = "node_alias_secret"

// aliasPrefix starts every alias, so a reader sees at once that it is not a device name.
const aliasPrefix = "dev-"

type nodeAliases struct {
	once   sync.Once
	secret []byte
}

// aliasSecret is the hub's alias secret, created and stored on first use. Every process of a hub reads the same
// row, so an alias survives restarts.
func (s *Server) aliasSecret() []byte {
	s.aliases.once.Do(func() {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			panic("node alias secret: " + err.Error())
		}
		v, err := s.st.EnsureMeta(aliasMetaKey, hex.EncodeToString(b))
		if sec, derr := hex.DecodeString(v); err == nil && derr == nil && len(sec) >= 16 {
			s.aliases.secret = sec
			return
		}
		// Without the stored secret, aliases are stable for this process only: still opaque, never the name.
		slog.Error("node alias secret not stored; aliases change on restart", "err", err)
		s.aliases.secret = b
	})
	return s.aliases.secret
}

// nodeAlias is the opaque name other accounts know node name (node key keyID) by: "dev-" and 16 base32
// characters (80 bits).
func (s *Server) nodeAlias(name string, keyID int64) string {
	m := hmac.New(sha256.New, s.aliasSecret())
	m.Write([]byte("kinherd-node-alias-v1\x00" + strconv.FormatInt(keyID, 10) + "\x00" + name))
	return aliasPrefix + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(m.Sum(nil)[:10]))
}

// shownName is the name buyer-facing answers give o's node: its real name for the buyer's own devices and devices
// shared with the buyer's account in a trusted group (for any model: the group pages name them, so one device never
// shows up to a buyer under both names), the alias for every other account's device.
func (s *Server) shownName(o offer) string {
	if o.named {
		return o.node
	}
	return s.nodeAlias(o.node, o.keyID)
}

// bindingName is the name GET /v1/sealing/keys gives o's node, which the client binds its envelope to (docs/E2E.md
// §3). Another account's device gets its alias when it opens alias-bound requests; an older node opens only its
// real name, so it keeps that name (market.requireSealAlias leaves such nodes out of other accounts' offers).
func (s *Server) bindingName(o offer) string {
	if o.named || !o.sealAlias {
		return o.node
	}
	return s.nodeAlias(o.node, o.keyID)
}

// knowsDevice: account buyer knows node key keyID by its real name because it is shared with buyer's account in a
// trusted group (for any model; the group pages name it).
func (s *Server) knowsDevice(buyer, keyID int64) bool {
	if keyID == 0 || !s.groupsEnabled() {
		return false
	}
	ok, err := s.st.SharesDeviceWith(buyer, keyID)
	return err == nil && ok
}

// noteShown records, for one request, the names the answer may give the nodes it can run on (runOn's servedBy and
// error messages).
func (s *Server) noteShown(ri *reqInfo, os []offer) {
	for _, o := range os {
		if o.named {
			continue
		}
		if ri.shown == nil {
			ri.shown = map[string]string{}
		}
		ri.shown[o.node] = s.shownName(o)
	}
}

// shownNode is node as this request's answer names it (the real name unless noteShown recorded an alias).
func (ri *reqInfo) shownNode(node string) string {
	if a, ok := ri.shown[node]; ok {
		return a
	}
	return node
}

// redactNodes replaces, in a message for the buyer, the real name of every node noteShown recorded by its alias.
func (ri *reqInfo) redactNodes(msg string) string {
	if len(ri.shown) == 0 {
		return msg
	}
	// one pass, longest names first: a name that is a prefix of another (alice.tv, alice.tv2) never rewrites part
	// of the longer one
	names := make([]string, 0, len(ri.shown))
	for name := range ri.shown {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		if len(names[i]) != len(names[j]) {
			return len(names[i]) > len(names[j])
		}
		return names[i] < names[j]
	})
	pairs := make([]string, 0, 2*len(names))
	for _, name := range names {
		pairs = append(pairs, name, ri.shown[name])
	}
	return strings.NewReplacer(pairs...).Replace(msg)
}
