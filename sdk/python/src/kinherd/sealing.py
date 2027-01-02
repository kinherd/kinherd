# SPDX-License-Identifier: Apache-2.0
"""End-to-end sealing for Kinherd (docs/E2E.md).

Seals a request to a node's job key so the hub and Cloudflare relay only ciphertext, and opens the node's sealed
answer. HPKE (RFC 9180) base mode, DHKEM(X25519, HKDF-SHA256) / HKDF-SHA256 / ChaCha20-Poly1305, implemented on
the primitives of the ``cryptography`` package (pip install cryptography; any version >= 3.4 has them).

Typical use (relay):

    keys = GET /v1/sealing/keys?model=clip-l14-336     # {"keys": [{"node": ..., "jobKey": {...}}, ...]}
    jk = JobKey.from_json(keys["keys"][0]["jobKey"])
    jk.verify(pinned_fingerprint=pins[node])           # raises SealingError (job_key_unpinned without a pin)
    # first contact with an own node, as an explicit choice only:
    #   pins[node] = jk.verify(pinned_fingerprint=None, trust_on_first_use=True)
    env, pending = seal_request(jk.public, Binding(node, model), "image/jpeg", jpeg_bytes)
    r = POST /v1/models/clip-l14-336/run  Content-Type: application/aigw-sealed  body=env
    ct, body = pending.open_response(base64.b64decode(r.json()["sealed"]))

Nothing here logs or stores payloads.
"""

from __future__ import annotations

import base64
import hashlib
import hmac
import json
import os
import struct
import time
import urllib.parse
from dataclasses import dataclass
from typing import Mapping, Optional, Tuple

from cryptography.exceptions import InvalidSignature, InvalidTag
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec, ed25519, x25519
from cryptography.hazmat.primitives.ciphers.aead import ChaCha20Poly1305

from . import _http

CONTENT_TYPE = "application/aigw-sealed"
MAGIC = b"AIGW"
VERSION = 1
KIND_REQUEST = 1
KIND_RESPONSE = 2
HEADER_LEN = 46  # magic 4, version 1, kind 1, kid 8, enc 32
TAG_LEN = 16
MAX_SKEW = 300  # seconds a request's iat may differ from the node's clock
MAX_ENVELOPE = 64 << 20

INFO_REQUEST = b"aigw-sealed-v1 request"
INFO_RESPONSE = b"aigw-sealed-v1 response"
JOBKEY_CONTEXT = "aigw-jobkey-v1"
REQUEST_OVERHEAD = HEADER_LEN + 42 + TAG_LEN  # what a request envelope adds to its content type and body (docs/E2E.md §3)

KEM_ID, KDF_ID, AEAD_ID = 0x0020, 0x0001, 0x0003
_KEM_SUITE = b"KEM" + struct.pack(">H", KEM_ID)
_HPKE_SUITE = b"HPKE" + struct.pack(">HHH", KEM_ID, KDF_ID, AEAD_ID)


class SealingError(Exception):
    """A seal, open or job-key check failed. ``code`` is the wire error code (docs/E2E.md §7), or ``unavailable`` /
    ``outcome_unknown`` as in ``kinherd.HubError``. ``status`` is the HTTP status of the answer behind it, 0 without one.
    ``headers`` are those of a refused question for the job keys: with 429, ``Retry-After`` says in how many seconds to
    try again. ``request_id`` is set when run_sealed() got an answer that does not open: ``kinherd.report()`` takes it."""

    def __init__(self, code: str, message: str, status: int = 0, headers: Optional[Mapping[str, str]] = None,
                 request_id: str = ""):
        super().__init__(f"{code}: {message}")
        self.code, self.message, self.status = code, message, status
        self.headers, self.request_id = headers or {}, request_id


# ---------------------------------------------------------------------------------------------------- HPKE base


def _extract(salt: bytes, ikm: bytes) -> bytes:
    return hmac.new(salt or b"\x00" * 32, ikm, hashlib.sha256).digest()


def _expand(prk: bytes, info: bytes, length: int) -> bytes:
    out, t, i = b"", b"", 1
    while len(out) < length:
        t = hmac.new(prk, t + info + bytes([i]), hashlib.sha256).digest()
        out += t
        i += 1
    return out[:length]


def _labeled_extract(suite: bytes, salt: bytes, label: bytes, ikm: bytes) -> bytes:
    return _extract(salt, b"HPKE-v1" + suite + label + ikm)


def _labeled_expand(suite: bytes, prk: bytes, label: bytes, info: bytes, length: int) -> bytes:
    return _expand(prk, struct.pack(">H", length) + b"HPKE-v1" + suite + label + info, length)


def x25519_public(sk: bytes) -> bytes:
    return x25519.X25519PrivateKey.from_private_bytes(sk).public_key().public_bytes(
        serialization.Encoding.Raw, serialization.PublicFormat.Raw)


def _dh(sk: bytes, pk: bytes) -> bytes:
    try:
        return x25519.X25519PrivateKey.from_private_bytes(sk).exchange(x25519.X25519PublicKey.from_public_bytes(pk))
    except ValueError as e:  # all-zero shared secret (small-order point)
        raise SealingError("sealed_invalid", "bad X25519 public key") from e


def derive_key_pair(ikm: bytes) -> Tuple[bytes, bytes]:
    """RFC 9180 §7.1.3 DeriveKeyPair for X25519: (sk, pk)."""
    prk = _labeled_extract(_KEM_SUITE, b"", b"dkp_prk", ikm)
    sk = _labeled_expand(_KEM_SUITE, prk, b"sk", b"", 32)
    return sk, x25519_public(sk)


def _shared_secret(dh: bytes, enc: bytes, pk_r: bytes) -> bytes:
    prk = _labeled_extract(_KEM_SUITE, b"", b"eae_prk", dh)
    return _labeled_expand(_KEM_SUITE, prk, b"shared_secret", enc + pk_r, 32)


class Context:
    """An HPKE base-mode context (one direction, sequence numbers from 0)."""

    def __init__(self, shared: bytes, info: bytes):
        psk_id_hash = _labeled_extract(_HPKE_SUITE, b"", b"psk_id_hash", b"")
        info_hash = _labeled_extract(_HPKE_SUITE, b"", b"info_hash", info)
        ksc = b"\x00" + psk_id_hash + info_hash
        secret = _labeled_extract(_HPKE_SUITE, shared, b"secret", b"")
        self.key = _labeled_expand(_HPKE_SUITE, secret, b"key", ksc, 32)
        self.base_nonce = _labeled_expand(_HPKE_SUITE, secret, b"base_nonce", ksc, 12)
        self.exporter_secret = _labeled_expand(_HPKE_SUITE, secret, b"exp", ksc, 32)
        self.seq = 0
        self._aead = ChaCha20Poly1305(self.key)

    def _nonce(self) -> bytes:
        s = self.seq.to_bytes(12, "big")
        return bytes(a ^ b for a, b in zip(self.base_nonce, s))

    def seal(self, aad: bytes, pt: bytes) -> bytes:
        ct = self._aead.encrypt(self._nonce(), pt, aad)
        self.seq += 1
        return ct

    def open(self, aad: bytes, ct: bytes) -> bytes:
        try:
            pt = self._aead.decrypt(self._nonce(), ct, aad)
        except InvalidTag as e:
            raise SealingError("sealed_invalid", "the envelope does not open") from e
        self.seq += 1
        return pt


def setup_base_s(pk_r: bytes, info: bytes, sk_e: Optional[bytes] = None) -> Tuple[bytes, Context]:
    """SetupBaseS: (enc, sender context). sk_e fixes the ephemeral key (test vectors only)."""
    if sk_e is None:
        sk_e = os.urandom(32)
    enc = x25519_public(sk_e)
    return enc, Context(_shared_secret(_dh(sk_e, pk_r), enc, pk_r), info)


def setup_base_r(enc: bytes, sk_r: bytes, info: bytes) -> Context:
    pk_r = x25519_public(sk_r)
    return Context(_shared_secret(_dh(sk_r, enc), enc, pk_r), info)


# ---------------------------------------------------------------------------------------------------- envelope


def key_id(pub: bytes) -> str:
    """16 hex: the first 8 bytes of SHA-256 of the raw 32-byte X25519 public key."""
    return hashlib.sha256(pub).hexdigest()[:16]


@dataclass(frozen=True)
class Binding:
    """What the AAD binds a request to: the node's name, the model id and (direct calls) the ticket's jti."""

    node: str
    model: str
    jti: str = ""

    def aad(self, header14: bytes) -> bytes:
        for v in (self.node, self.model, self.jti):
            if "\x00" in v:
                raise SealingError("sealed_invalid", "binding fields must not contain NUL")
        return header14 + b"aigw-req-v1\x00" + "\x00".join((self.node, self.model, self.jti)).encode()


def _check_ct(ct: str) -> bytes:
    b = ct.encode("ascii", "strict") if all(0x20 <= ord(c) <= 0x7E for c in ct) else None
    if not b or len(b) > 255:
        raise SealingError("sealed_invalid", "content type: 1-255 printable ASCII characters")
    return b


def _header(kind: int, kid: bytes, enc: bytes) -> bytes:
    return MAGIC + bytes([VERSION, kind]) + kid + enc


def parse_header(env: bytes) -> Tuple[int, str, bytes]:
    """(kind, kid hex, enc) of an envelope, without opening it (what the hub does)."""
    if len(env) < HEADER_LEN + TAG_LEN or env[:4] != MAGIC:
        raise SealingError("sealed_invalid", "not an aigw-sealed envelope")
    if len(env) > MAX_ENVELOPE:
        raise SealingError("sealed_invalid", "envelope too large")
    if env[4] != VERSION:
        raise SealingError("sealed_invalid", f"unsupported envelope version {env[4]}")
    if env[5] not in (KIND_REQUEST, KIND_RESPONSE):
        raise SealingError("sealed_invalid", "unknown envelope kind")
    return env[5], env[6:14].hex(), env[14:46]


class PendingResponse:
    """Holds the per-request response key; opens exactly the answer to that request."""

    def __init__(self, rk_sk: bytes, req_enc: bytes):
        self._rk_sk = rk_sk
        self._req_enc = req_enc
        self._rk_kid = bytes.fromhex(key_id(x25519_public(rk_sk)))

    def open_response(self, env: bytes) -> Tuple[str, bytes]:
        kind, _, enc = parse_header(env)
        if kind != KIND_RESPONSE or env[6:14] != self._rk_kid:
            raise SealingError("sealed_invalid", "not the answer to this request")
        ctx = setup_base_r(enc, self._rk_sk, INFO_RESPONSE)
        pt = ctx.open(env[:14] + b"aigw-resp-v1\x00" + self._req_enc, env[HEADER_LEN:])
        if len(pt) < 2 or pt[0] != 0 or len(pt) < 2 + pt[1]:
            raise SealingError("sealed_invalid", "malformed response plaintext")
        n = pt[1]
        ct = pt[2:2 + n].decode("ascii", "replace")
        _check_ct(ct)
        return ct, pt[2 + n:]


def seal_request(job_pub: bytes, binding: Binding, content_type: str, body: bytes, *, now: Optional[int] = None,
                 _sk_e: Optional[bytes] = None, _rk_sk: Optional[bytes] = None) -> Tuple[bytes, PendingResponse]:
    """Seal body to a node's job key. Returns (envelope, pending) where pending opens the node's answer.

    _sk_e / _rk_sk fix the ephemeral and response keys (test vectors only; never pass them otherwise).
    """
    if len(job_pub) != 32:
        raise SealingError("sealed_invalid", "job key: 32 bytes")
    ctb = _check_ct(content_type)
    rk_sk = _rk_sk if _rk_sk is not None else os.urandom(32)
    iat = int(time.time()) if now is None else int(now)
    enc, ctx = setup_base_s(job_pub, INFO_REQUEST, _sk_e)
    header = _header(KIND_REQUEST, bytes.fromhex(key_id(job_pub)), enc)
    pt = b"\x00" + struct.pack(">Q", iat) + x25519_public(rk_sk) + bytes([len(ctb)]) + ctb + body
    env = header + ctx.seal(binding.aad(header[:14]), pt)
    if len(env) > MAX_ENVELOPE:
        raise SealingError("sealed_invalid", "envelope too large")
    return env, PendingResponse(rk_sk, enc)


@dataclass
class OpenedRequest:
    content_type: str
    iat: int
    body: bytes
    enc: bytes
    response_key: bytes

    def seal_response(self, content_type: str, body: bytes, *, _sk_e: Optional[bytes] = None) -> bytes:
        ctb = _check_ct(content_type)
        enc, ctx = setup_base_s(self.response_key, INFO_RESPONSE, _sk_e)
        header = _header(KIND_RESPONSE, bytes.fromhex(key_id(self.response_key)), enc)
        return header + ctx.seal(header[:14] + b"aigw-resp-v1\x00" + self.enc, b"\x00" + bytes([len(ctb)]) + ctb + body)


def open_request(job_sk: bytes, binding: Binding, env: bytes) -> OpenedRequest:
    """Node side (also used by tests): open a sealed request addressed to job_sk."""
    kind, kid, enc = parse_header(env)
    if kind != KIND_REQUEST:
        raise SealingError("sealed_invalid", "not a request envelope")
    if kid != key_id(x25519_public(job_sk)):
        raise SealingError("job_key_unknown", "sealed to another job key")
    pt = setup_base_r(enc, job_sk, INFO_REQUEST).open(binding.aad(env[:14]), env[HEADER_LEN:])
    if len(pt) < 42 or pt[0] != 0 or len(pt) < 42 + pt[41]:
        raise SealingError("sealed_invalid", "malformed request plaintext")
    (iat,) = struct.unpack(">Q", pt[1:9])
    n = pt[41]
    ct = pt[42:42 + n].decode("ascii", "replace")
    _check_ct(ct)
    return OpenedRequest(ct, iat, pt[42 + n:], enc, pt[9:41])


# ---------------------------------------------------------------------------------------------------- job keys


def _b64(b: bytes) -> str:
    return base64.b64encode(b).decode()


def fingerprint(device_pub: bytes) -> str:
    """Full device-key fingerprint: lower-case hex SHA-256 of the device public key bytes."""
    return hashlib.sha256(device_pub).hexdigest()


def short_fingerprint(fp_hex: str) -> str:
    """The 20-hex form people compare: 'ab12 cd34 ef56 7890 1234'."""
    s = fp_hex[:20]
    return " ".join(s[i:i + 4] for i in range(0, 20, 4))


def jobkey_message(kid: str, pub_b64: str, iat: int, exp: int, v: int = 1) -> bytes:
    """What the device key signs for a bundle of version v: 1 (a node's own job key) or 2 (a per-buyer job key,
    docs/E2E.md §3 "Per-buyer keys"; same fields, the version is part of what is signed)."""
    return f"aigw-jobkey-v{v}\n{kid}\n{pub_b64}\n{iat}\n{exp}".encode()


@dataclass
class JobKey:
    """A node's signed job key bundle (hello "jobKey", /v1/sealing/keys)."""

    kid: str
    public: bytes
    iat: int
    exp: int
    alg: str
    device_pub: bytes
    sig: bytes
    raw: dict
    v: int = 1

    @classmethod
    def from_json(cls, o: dict) -> "JobKey":
        try:
            v = o.get("v")
            if v not in (1, 2) or isinstance(v, bool):
                raise SealingError("sealed_invalid", "job key: unsupported version")
            d = o["device"]
            return cls(o["kid"], base64.b64decode(o["pub"], validate=True), int(o["iat"]), int(o["exp"]), d["alg"],
                       base64.b64decode(d["pub"], validate=True), base64.b64decode(o["sig"], validate=True), o, v)
        except (KeyError, TypeError, ValueError) as e:
            raise SealingError("sealed_invalid", f"job key: malformed ({e})") from e

    @property
    def fingerprint(self) -> str:
        return fingerprint(self.device_pub)

    def validate(self, now: Optional[int] = None) -> None:
        """Check kid, lifetime and the device key's signature only. The bundle is self-signed, so this proves
        nothing about *which* device holds it: clients use verify(), which also requires a pin."""
        now = int(time.time()) if now is None else now
        if len(self.public) != 32 or self.kid != key_id(self.public):
            raise SealingError("sealed_invalid", "job key: kid does not match the key")
        if not (self.iat - 86400 <= now < self.exp) or self.exp - self.iat > 31 * 86400:
            raise SealingError("job_key_unknown", "job key expired or not yet valid")
        msg = jobkey_message(self.kid, self.raw["pub"], self.iat, self.exp, self.v)
        try:
            if self.alg == "ed25519":
                ed25519.Ed25519PublicKey.from_public_bytes(self.device_pub).verify(self.sig, msg)
            elif self.alg == "es256":
                k = serialization.load_der_public_key(self.device_pub)
                if not isinstance(k, ec.EllipticCurvePublicKey) or k.curve.name != "secp256r1":
                    raise SealingError("sealed_invalid", "job key: es256 needs a P-256 key")
                k.verify(self.sig, msg, ec.ECDSA(hashes.SHA256()))
            else:
                raise SealingError("sealed_invalid", f"job key: unknown alg {self.alg!r}")
        except (InvalidSignature, ValueError) as e:
            raise SealingError("sealed_invalid", "job key: bad device signature") from e

    def verify(self, now: Optional[int] = None, pinned_fingerprint: Optional[str] = None, *,
               trust_on_first_use: bool = False) -> str:
        """The client's check before sealing: validate(), then the device fingerprint must match the pin.

        Fails closed: without a pin it raises job_key_unpinned, unless trust_on_first_use=True is passed as an
        explicit choice; the caller must then store the returned fingerprint as the node's pin. Returns the full
        device fingerprint (64 hex).
        """
        self.validate(now)
        got = self.fingerprint
        if pinned_fingerprint is None or not pinned_fingerprint.strip():
            if not trust_on_first_use:
                raise SealingError("job_key_unpinned", "no pinned fingerprint for this device. If it is yours, pin the "
                                   "one it shows. A stranger's you cannot check: trust_on_first_use=True takes the one "
                                   "the hub names now; keep it as the pin. A device you pinned before may be offline, or "
                                   "back under a new name after it was installed again")
            return got
        want = pinned_fingerprint.replace(" ", "").replace(":", "").lower()
        if len(want) < 20 or len(want) > len(got) or not hmac.compare_digest(got[:len(want)], want):
            raise SealingError("job_key_mismatch", "the device's fingerprint is not the pinned one: its app or node was "
                               "installed again, or it is another device or a key of the hub")
        return got


def sign_jobkey_ed25519(job_pub: bytes, device_seed: bytes, iat: int, exp: int, v: int = 1) -> dict:
    """Build a bundle of version v signed by an Ed25519 device key (what node-linux does)."""
    sk = ed25519.Ed25519PrivateKey.from_private_bytes(device_seed)
    dpub = sk.public_key().public_bytes(serialization.Encoding.Raw, serialization.PublicFormat.Raw)
    kid, pub = key_id(job_pub), _b64(job_pub)
    return {"v": v, "kid": kid, "pub": pub, "iat": iat, "exp": exp, "device": {"alg": "ed25519", "pub": _b64(dpub)},
            "sig": _b64(sk.sign(jobkey_message(kid, pub, iat, exp, v)))}


def decode_sealed_answer(answer: dict) -> bytes:
    """The envelope from a hub or node JSON answer ({"sealed": "<base64>", ...})."""
    s = answer.get("sealed")
    if not isinstance(s, str):
        raise SealingError("sealed_invalid", "the answer carries no sealed body")
    return base64.b64decode(s, validate=True)


def open_answer(pending: PendingResponse, answer: dict) -> Tuple[str, dict]:
    """Open a JSON answer and parse the node's JSON body inside."""
    ct, body = pending.open_response(decode_sealed_answer(answer))
    return ct, json.loads(body)


# ---------------------------------------------------------------------------------------------------- relay helper


# Error codes an answer to a sealed request may carry without a sealed body: the envelope checks before the node
# opens it (docs/E2E.md §7) and errors the hub produces itself. Any other unsealed answer is refused.
PLAIN_ERROR_CODES = frozenset({
    "sealed_invalid", "sealed_stale", "sealed_replay", "job_key_unknown",
    "unauthorized", "forbidden", "model_forbidden", "model_not_found", "not_found", "payload_too_large",
    "length_required", "unsupported_media_type", "rate_limited", "quota_exceeded", "busy", "token_rate_limited",
    "insufficient_credits", "max_price_exceeded", "budget_exceeded", "market_disabled", "not_local",
    "peer_unavailable", "unavailable", "timeout", "client_closed_request", "internal", "bad_request",
    "loop_detected", "node_pending",
})


def _pin_for(node: str, jk: "JobKey", pins: dict) -> Optional[str]:
    """The pin that applies: the one stored for the node name, or any stored pin naming its device key."""
    if pins.get(node):
        return pins[node]
    for p in pins.values():
        want = (p or "").replace(" ", "").replace(":", "").lower()
        if len(want) >= 20 and jk.fingerprint.startswith(want):
            return p
    return None


def run_sealed(hub: str, api_key: str, model: str, content_type: str, body: bytes, pins: dict, *,
               trust_on_first_use: bool = False, timeout: float = 60.0) -> Tuple[int, dict, Optional[dict]]:
    """Run one sealed job through a hub's relay (docs/E2E.md §6).

    Fetches GET /v1/sealing/keys?model=…, then picks the node to seal to. A pin always wins: when any offered node is
    pinned in ``pins`` (by node name, or by its device fingerprint under another name), only pinned nodes whose
    device key matches are used. Only when no offered node is pinned does trust_on_first_use=True take the first
    valid key and store its fingerprint in ``pins`` (persist the dict). Without a pin and without TOFU it fails
    closed (job_key_unpinned). A caller that holds pins should keep TOFU off: a hub that hides every pinned node
    would otherwise push it to a key of the hub's choosing. Returns (status, the hub's clear metadata, the node's opened JSON body, or None for an
    error before the node opened the request). A 2xx without a sealed body, or an unsealed error code that only a
    node could produce, raises sealed_invalid. A hub that is not reached, and a non-2xx answer whose body is not a JSON
    object (a proxy's error page), raise unavailable, with the status in the message. When every device costs more than
    the key pays, or has, the hub's own code is raised (max_price_exceeded, insufficient_credits), and so it is when none
    takes a request now (busy, rate_limited), with Retry-After in the error's ``headers``: nothing was sent. A
    request that was sent but got no answer raises outcome_unknown: it may have run, so do not repeat it blindly.
    The metadata of an opened answer has the number of the request as ``requestId``, for ``kinherd.report()``.
    """
    def call(method, path, data=None, ctype=None):
        try:
            st, headers, obj = _http.call(hub, api_key, method, path, data, ctype, timeout=timeout, cap=2 * MAX_ENVELOPE)
        except _http.HubError as e:
            raise SealingError("sealed_invalid" if e.code == "protocol" else e.code, e.message, e.status) from e
        return st, headers, obj

    path = "/v1/sealing/keys?model=" + urllib.parse.quote(model)
    if body:  # where a run's price depends on its size, the hub names the nodes within the key's limit for it
        path += f"&bytes={REQUEST_OVERHEAD + len(content_type) + len(body)}"
    st, headers, keys = call("GET", path)
    if st in (402, 429) and isinstance(keys.get("error"), dict):  # too dear, too few credits, or later: the hub says which
        raise SealingError(str(keys["error"].get("code") or "internal"), str(keys["error"].get("message") or f"HTTP {st}"), st, headers)
    if st != 200:
        raise SealingError("job_key_unknown", f"GET /v1/sealing/keys: {st} {keys}", st, headers)
    cands, last = [], None
    for k in keys.get("keys", []):
        try:
            cands.append((k["node"], JobKey.from_json(k["jobKey"])))
        except (SealingError, KeyError, TypeError) as e:
            last = e if isinstance(e, SealingError) else SealingError("sealed_invalid", f"malformed key entry ({e})")
    chosen = None
    pinned = [(n, jk, _pin_for(n, jk, pins)) for n, jk in cands if _pin_for(n, jk, pins)]
    for n, jk, pin in pinned:
        try:
            jk.verify(pinned_fingerprint=pin)
            chosen = (n, jk)
            break
        except SealingError as e:
            last = e
    if chosen is None and not pinned:
        for n, jk in cands:
            try:
                pins[n] = jk.verify(pinned_fingerprint=None, trust_on_first_use=trust_on_first_use)
                chosen = (n, jk)
                break
            except SealingError as e:
                last = e
    if chosen is None:
        raise last or SealingError("job_key_unknown", "no node with a job key serves this model")
    node, jk = chosen
    env, pending = seal_request(jk.public, Binding(node, model), content_type, body)
    st, headers, ans = call("POST", f"/v1/models/{urllib.parse.quote(model)}/run", env, CONTENT_TYPE)
    request_id = headers.get("X-Request-ID") or ""
    if "sealed" not in ans:
        code = (ans.get("error") or {}).get("code") if isinstance(ans.get("error"), dict) else None
        if 200 <= st < 300:
            raise SealingError("sealed_invalid", f"a {st} answer without a sealed body", st, request_id=request_id)
        if code not in PLAIN_ERROR_CODES:
            raise SealingError("sealed_invalid", f"plain error {st} {code!r}, which only a sealed answer may carry")
        return st, ans, None
    try:
        _, inner = open_answer(pending, ans)
    except (SealingError, ValueError) as e:
        raise SealingError("sealed_invalid", f"the answer does not open ({e})", st, request_id=request_id) from e
    meta = {k2: v for k2, v in ans.items() if k2 != "sealed"}
    if request_id:
        meta["requestId"] = request_id
    return st, meta, inner


def chat_sealed(hub: str, api_key: str, model: str, messages, pins: dict, *, trust_on_first_use: bool = False,
                timeout: float = 310.0, **params) -> Tuple[dict, dict]:
    """One sealed chat completion: (the ``chat.completion`` object, the hub's clear metadata).

    ``messages`` may be a string (one user message) or OpenAI messages; ``params`` (``max_tokens``, ``temperature``, …)
    join them in the sealed body. The answer comes in one piece, never streamed. Pins work as in run_sealed(). Any
    answer but a success raises SealingError with the hub's or the node's code, message and status.
    """
    if isinstance(messages, str):
        messages = [{"role": "user", "content": messages}]
    body = json.dumps({**params, "messages": list(messages)}).encode()
    st, meta, inner = run_sealed(hub, api_key, model, "application/json", body, pins,
                                 trust_on_first_use=trust_on_first_use, timeout=timeout)
    if 200 <= st < 300 and isinstance(inner, dict):
        return inner, meta
    err = (inner if isinstance(inner, dict) else meta).get("error")
    err = err if isinstance(err, dict) else {}
    raise SealingError(str(err.get("code") or "internal"), str(err.get("message") or f"HTTP {st}"), st)
