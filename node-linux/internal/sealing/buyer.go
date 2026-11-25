// SPDX-License-Identifier: Apache-2.0

package sealing

import (
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"strconv"
	"sync"
	"time"
)

// Per-buyer keys (docs/E2E.md §3, "Per-buyer keys"): for each buyer pseudonym the hub names, a node shows a device
// key and job keys of their own, derived from one long-term secret, so buyers who compare what they were given
// find nothing in common. Nothing is stored per buyer: every key is recomputed from the secret and the pseudonym.

// Per-buyer job key periods: each buyer has its own phase, an offset in [0, BuyerPeriod) derived from the job secret
// (BuyerPhase), so the bundles' iat and exp say nothing common to the buyers of one process. Period p of buyer b in
// a process that started at S runs from S − phase(b) + p·BuyerPeriod, and its key is valid BuyerLifetime from then,
// so the previous period's key keeps opening requests for one more day.
const (
	BuyerPeriod   = 7 * 24 * time.Hour
	BuyerLifetime = 8 * 24 * time.Hour
)

// Buyer pseudonym limits: 16–64 characters of [a-z0-9].
const (
	MinBuyerLen = 16
	MaxBuyerLen = 64
)

// DefaultBuyerCache bounds how many buyers' derived keys a BuyerKeys keeps (a cache: anything evicted is derived
// again when needed).
const DefaultBuyerCache = 256

// ValidBuyer reports whether s is a well-formed buyer pseudonym.
func ValidBuyer(s string) bool {
	if len(s) < MinBuyerLen || len(s) > MaxBuyerLen {
		return false
	}
	for _, c := range []byte(s) {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

func hmac256(key []byte, msg string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(msg))
	return m.Sum(nil)
}

// BuyerDeviceSeed is the Ed25519 seed of the device key for one buyer pseudonym: HMAC-SHA256(secret,
// "kinherd-buyer-device-v1" ‖ 0x00 ‖ buyer). The same secret and pseudonym always give the same key (what that
// buyer pins).
func BuyerDeviceSeed(secret []byte, buyer string) []byte {
	return hmac256(secret, "kinherd-buyer-device-v1\x00"+buyer)
}

// BuyerJobSeed is the X25519 private key of the job key for one buyer pseudonym and period: HMAC-SHA256(jobSecret,
// "kinherd-buyer-job-v1" ‖ 0x00 ‖ buyer ‖ 0x00 ‖ period in decimal).
func BuyerJobSeed(jobSecret []byte, buyer string, period int64) []byte {
	return hmac256(jobSecret, "kinherd-buyer-job-v1\x00"+buyer+"\x00"+strconv.FormatInt(period, 10))
}

// BuyerPhase is buyer's period offset: the first 8 bytes of HMAC-SHA256(jobSecret, "kinherd-buyer-phase-v1" ‖ 0x00 ‖
// buyer) as a big-endian unsigned integer, modulo BuyerPeriod in seconds.
func BuyerPhase(jobSecret []byte, buyer string) time.Duration {
	h := hmac256(jobSecret, "kinherd-buyer-phase-v1\x00"+buyer)
	return time.Duration(binary.BigEndian.Uint64(h[:8])%uint64(BuyerPeriod/time.Second)) * time.Second
}

// ErrBadBuyer refuses a malformed buyer pseudonym.
var ErrBadBuyer = errors.New("malformed buyer pseudonym")

// BuyerKeys derives a node's per-buyer device keys (from the long-term device secret) and job keys (from a secret
// made fresh for this process, so a restart never reuses a job key: the replay cache is per process). It keeps at
// most Max buyers' keys in a cache. Safe for concurrent use.
type BuyerKeys struct {
	device []byte
	job    []byte
	start  time.Time
	now    func() time.Time
	max    int

	mu    sync.Mutex
	cache map[string]*buyerEntry
	tick  uint64
}

type buyerEntry struct {
	origin time.Time // start of period 0: the process start minus the buyer's phase
	dev    ed25519.PrivateKey
	period int64
	cur    *ecdh.PrivateKey
	prev   *ecdh.PrivateKey // period − 1, nil in period 0
	bundle *JobKey
	used   uint64
}

// NewBuyerKeys derives from deviceSecret (at least 32 bytes; a node uses its device seed) with a fresh job secret.
// start is the process start (whole seconds); each buyer's periods are offset from it by BuyerPhase. now nil = time.Now; max ≤ 0 = DefaultBuyerCache.
func NewBuyerKeys(deviceSecret []byte, start time.Time, now func() time.Time, max int) (*BuyerKeys, error) {
	if len(deviceSecret) < 32 {
		return nil, errors.New("per-buyer keys: the device secret must be at least 32 bytes")
	}
	job := make([]byte, 32)
	if _, err := rand.Read(job); err != nil {
		return nil, err
	}
	if now == nil {
		now = time.Now
	}
	if max <= 0 {
		max = DefaultBuyerCache
	}
	return &BuyerKeys{device: append([]byte(nil), deviceSecret...), job: job, start: time.Unix(start.Unix(), 0), now: now, max: max,
		cache: map[string]*buyerEntry{}}, nil
}

func period(origin, now time.Time) int64 {
	if now.Before(origin) {
		return 0
	}
	return int64(now.Sub(origin) / BuyerPeriod)
}

func (b *BuyerKeys) jobKey(buyer string, p int64) *ecdh.PrivateKey {
	k, err := ecdh.X25519().NewPrivateKey(BuyerJobSeed(b.job, buyer, p))
	if err != nil { // 32 bytes always make an X25519 key
		panic("per-buyer job key: " + err.Error())
	}
	return k
}

// entryLocked returns buyer's keys for the current period, deriving (and caching) them when needed.
func (b *BuyerKeys) entryLocked(buyer string) *buyerEntry {
	b.tick++
	e := b.cache[buyer]
	if e == nil {
		if len(b.cache) >= b.max {
			var lru string
			var oldest uint64
			for k, v := range b.cache {
				if lru == "" || v.used < oldest {
					lru, oldest = k, v.used
				}
			}
			delete(b.cache, lru)
		}
		e = &buyerEntry{dev: ed25519.NewKeyFromSeed(BuyerDeviceSeed(b.device, buyer)), period: -1,
			origin: b.start.Add(-BuyerPhase(b.job, buyer))}
		b.cache[buyer] = e
	}
	e.used = b.tick
	p := period(e.origin, b.now())
	if e.period != p {
		e.period, e.cur, e.prev = p, b.jobKey(buyer, p), nil
		if p > 0 {
			e.prev = b.jobKey(buyer, p-1)
		}
		iat := e.origin.Add(time.Duration(p) * BuyerPeriod)
		e.bundle = SignEd25519V(V2, e.cur.PublicKey(), e.dev, iat, iat.Add(BuyerLifetime))
	}
	return e
}

// Bundle is the v2 bundle for buyer in the current period.
func (b *BuyerKeys) Bundle(buyer string) (*JobKey, error) {
	if !ValidBuyer(buyer) {
		return nil, ErrBadBuyer
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	c := *b.entryLocked(buyer).bundle
	return &c, nil
}

// Proof signs the hub's name, the jobKeyFor nonce, the pseudonym and kid with buyer's device key (BuyerProofMessage),
// base64.
func (b *BuyerKeys) Proof(hub, nonce, buyer, kid string) (string, error) {
	if !ValidBuyer(buyer) {
		return "", ErrBadBuyer
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return base64.StdEncoding.EncodeToString(ed25519.Sign(b.entryLocked(buyer).dev, BuyerProofMessage(hub, nonce, buyer, kid))), nil
}

// Ring is the KeyRing of one buyer: its current period's job key and, for the first day of a period, the previous
// one. It opens nothing for a malformed pseudonym, and never another buyer's keys.
func (b *BuyerKeys) Ring(buyer string) KeyRing { return buyerRing{b, buyer} }

type buyerRing struct {
	b     *BuyerKeys
	buyer string
}

func (r buyerRing) JobPrivate(kid string) *ecdh.PrivateKey {
	if !ValidBuyer(r.buyer) {
		return nil
	}
	r.b.mu.Lock()
	defer r.b.mu.Unlock()
	now := r.b.now()
	e := r.b.entryLocked(r.buyer)
	if KeyID(e.cur.PublicKey().Bytes()) == kid {
		return e.cur
	}
	if e.prev != nil && now.Before(e.origin.Add(time.Duration(e.period-1)*BuyerPeriod+BuyerLifetime)) && KeyID(e.prev.PublicKey().Bytes()) == kid {
		return e.prev
	}
	return nil
}
