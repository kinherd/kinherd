// SPDX-License-Identifier: Apache-2.0

// Package jobkey keeps the node's end-to-end sealing keys (docs/E2E.md §2): a long-term Ed25519 device key (the
// identity clients pin) and X25519 job keys signed by it. A process starts with a fresh job key (so requests sealed
// to the previous process's key, whose replay cache is gone, cannot be replayed) and rotates it every RotateEvery
// while it runs; the previous key of this process keeps opening requests until it expires. Everything lives in one
// file, <config>/sealing.json, mode 0600, and one process at a time holds it (an flock on sealing.lock).
package jobkey

import (
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/sealing"
)

// Lifetimes: a job key is valid Lifetime and replaced when less than Lifetime − RotateEvery is left.
const (
	Lifetime    = 8 * 24 * time.Hour
	RotateEvery = 7 * 24 * time.Hour
)

// FileName is the key file in the config directory.
const FileName = "sealing.json"

type fileKey struct {
	Sk  []byte `json:"sk"` // raw X25519 private key
	IAT int64  `json:"iat"`
	Exp int64  `json:"exp"`
}

type file struct {
	Device []byte    `json:"deviceSeed"` // Ed25519 seed
	Cur    fileKey   `json:"current"`
	Prev   *fileKey  `json:"previous,omitempty"`
	Saved  time.Time `json:"savedAt"`
}

type key struct {
	priv     *ecdh.PrivateKey
	iat, exp time.Time
}

// Store is the node's sealing keys. Safe for concurrent use.
type Store struct {
	path string
	now  func() time.Time

	unlock func()

	mu     sync.Mutex
	device ed25519.PrivateKey
	cur    key
	prev   *key
	bundle *sealing.JobKey
	buyers *sealing.BuyerKeys // per-buyer keys (docs/E2E.md §3), derived from the device seed; set by load
}

// Open locks and loads <dir>/sealing.json, creating the device key on first use, and starts this process with a
// fresh job key. It fails when another process holds the keys. Close releases them.
func Open(dir string) (*Store, error) { return open(dir, time.Now) }

// Close releases the lock.
func (s *Store) Close() {
	if s.unlock != nil {
		s.unlock()
		s.unlock = nil
	}
}

func open(dir string, now func() time.Time) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	unlock, err := lockFile(filepath.Join(dir, "sealing.lock"))
	if err != nil {
		return nil, fmt.Errorf("sealing keys in use by another kinherd-node process (%w)", err)
	}
	s, err := load(dir, now)
	if err != nil {
		unlock()
		return nil, err
	}
	s.unlock = unlock
	return s, nil
}

func load(dir string, now func() time.Time) (*Store, error) {
	s, err := loadKeys(dir, now)
	if err != nil {
		return nil, err
	}
	// Per-buyer keys: device keys from the device seed (stable, what each buyer pins), job keys from a secret of
	// this process (a restart never reuses one). Nothing about buyers is stored.
	if s.buyers, err = sealing.NewBuyerKeys(s.device.Seed(), now(), now, BuyerCache); err != nil {
		return nil, err
	}
	return s, nil
}

// BuyerCache bounds how many buyers' derived keys are kept in memory (more are derived again when needed).
const BuyerCache = 256

func loadKeys(dir string, now func() time.Time) (*Store, error) {
	s := &Store{path: filepath.Join(dir, FileName), now: now}
	b, err := os.ReadFile(s.path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		_, dev, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
		s.device = dev
		if err := s.newKey(); err != nil {
			return nil, err
		}
		return s, s.save()
	case err != nil:
		return nil, err
	}
	var f file
	if err := json.Unmarshal(b, &f); err != nil || len(f.Device) != ed25519.SeedSize {
		return nil, fmt.Errorf("%s: malformed (delete it to create new sealing keys; clients must re-pin the node)", s.path)
	}
	s.device = ed25519.NewKeyFromSeed(f.Device)
	if _, err = decode(f.Cur); err != nil {
		return nil, fmt.Errorf("%s: %w", s.path, err)
	}
	// A new process: a fresh job key, and none of the previous process's keys (its replay cache is gone).
	if err := s.newKey(); err != nil {
		return nil, err
	}
	return s, s.save()
}

func decode(k fileKey) (key, error) {
	p, err := ecdh.X25519().NewPrivateKey(k.Sk)
	if err != nil {
		return key{}, errors.New("bad job key")
	}
	return key{priv: p, iat: time.Unix(k.IAT, 0), exp: time.Unix(k.Exp, 0)}, nil
}

func (s *Store) newKey() error {
	p, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	now := s.now()
	s.cur = key{priv: p, iat: now, exp: now.Add(Lifetime)}
	s.sign()
	return nil
}

func (s *Store) sign() {
	s.bundle = sealing.SignEd25519(s.cur.priv.PublicKey(), s.device, s.cur.iat, s.cur.exp)
}

func (s *Store) save() error {
	enc := func(k key) fileKey { return fileKey{Sk: k.priv.Bytes(), IAT: k.iat.Unix(), Exp: k.exp.Unix()} }
	f := file{Device: s.device.Seed(), Cur: enc(s.cur), Saved: s.now().UTC()}
	if s.prev != nil {
		p := enc(*s.prev)
		f.Prev = &p
	}
	b, _ := json.MarshalIndent(f, "", "  ")
	return config.WriteSecret(s.path, append(b, '\n'))
}

// Rotate replaces the job key when it is older than RotateEvery (or expired), keeping the old one as previous.
// It reports whether it rotated (the link then advertises the new bundle in a heartbeat).
func (s *Store) Rotate() (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if now.Sub(s.cur.iat) < RotateEvery && now.Before(s.cur.exp) {
		return false, nil
	}
	old := s.cur
	if err := s.newKey(); err != nil {
		return false, err
	}
	if now.Before(old.exp) {
		s.prev = &old
	} else {
		s.prev = nil
	}
	return true, s.save()
}

// Bundle is the current signed job key for hello and heartbeats.
func (s *Store) Bundle() *sealing.JobKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := *s.bundle
	return &b
}

// JobPrivate implements sealing.KeyRing: the current key, or the previous one until it expires.
func (s *Store) JobPrivate(kid string) *ecdh.PrivateKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for _, k := range []*key{&s.cur, s.prev} {
		if k != nil && now.Before(k.exp) && sealing.KeyID(k.priv.PublicKey().Bytes()) == kid {
			return k.priv
		}
	}
	return nil
}

// Proof signs the hub's name, its welcome nonce and kid with the device key (proof of possession v2,
// docs/E2E.md §2), base64.
func (s *Store) Proof(hub, nonce, kid string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return base64.StdEncoding.EncodeToString(ed25519.Sign(s.device, sealing.ProofMessage(hub, nonce, kid)))
}

// BuyerBundle is the v2 bundle this node shows buyer pseudonym buyer (docs/E2E.md §3, "Per-buyer keys").
func (s *Store) BuyerBundle(buyer string) (*sealing.JobKey, error) { return s.buyers.Bundle(buyer) }

// BuyerProof signs the hub's name, the jobKeyFor nonce, the pseudonym and kid with buyer's derived device key.
func (s *Store) BuyerProof(hub, nonce, buyer, kid string) (string, error) {
	return s.buyers.Proof(hub, nonce, buyer, kid)
}

// BuyerRing opens requests sealed to buyer's per-buyer job keys only.
func (s *Store) BuyerRing(buyer string) sealing.KeyRing { return s.buyers.Ring(buyer) }

// Fingerprint is the device key's full fingerprint (what clients pin; Short for display).
func (s *Store) Fingerprint() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bundle.Fingerprint()
}

// ReadFingerprint reads the device fingerprint from <dir>/sealing.json without creating anything ("" when none).
func ReadFingerprint(dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, FileName))
	if err != nil {
		return ""
	}
	var f file
	if json.Unmarshal(b, &f) != nil || len(f.Device) != ed25519.SeedSize {
		return ""
	}
	h := sha256.Sum256(ed25519.NewKeyFromSeed(f.Device).Public().(ed25519.PublicKey))
	return hex.EncodeToString(h[:])
}
