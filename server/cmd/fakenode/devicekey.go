// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
)

// loadDeviceKey reads the Ed25519 device key seed kept in path (64 hex characters, white space ignored). When the
// file does not exist, a new seed is written there with mode 0600, so the node keeps its device key, and the
// fingerprint clients pin, across restarts and hubs (docs/E2E.md §2). created reports a new key.
func loadDeviceKey(path string) (key ed25519.PrivateKey, created bool, err error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		seed := make([]byte, ed25519.SeedSize)
		if _, err := rand.Read(seed); err != nil {
			return nil, false, err
		}
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return nil, false, fmt.Errorf("device key %s: %w", path, err)
		}
		_, werr := f.WriteString(hex.EncodeToString(seed) + "\n")
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			_ = os.Remove(path)
			return nil, false, fmt.Errorf("device key %s: %w", path, werr)
		}
		return ed25519.NewKeyFromSeed(seed), true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("device key %s: %w", path, err)
	}
	seed, err := hex.DecodeString(strings.Join(strings.Fields(string(b)), ""))
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, false, fmt.Errorf("device key %s: want a %d-byte Ed25519 seed as hex", path, ed25519.SeedSize)
	}
	return ed25519.NewKeyFromSeed(seed), false, nil
}

// deviceFingerprint is the SHA-256 of the device's public key (64 hex), what the hub records and clients pin.
func deviceFingerprint(k ed25519.PrivateKey) string {
	h := sha256.Sum256(k.Public().(ed25519.PublicKey))
	return hex.EncodeToString(h[:])
}
