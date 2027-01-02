// SPDX-License-Identifier: Apache-2.0

// End-to-end sealing in the browser (docs/E2E.md) for the page /account/try: the browser seals a request to one device,
// only that device opens it, and only this request opens the answer. WebCrypto does X25519, HMAC-SHA256, Ed25519 and
// ECDSA; it has no ChaCha20-Poly1305, so that is here. Checked against the vectors in server/sealing/testdata.
//
// What it does not protect against: this file comes from the hub, so whoever can change it there can read what the
// page sends. A program on your own computer (the Python client, kinherd proxy) does not have this weakness.

const NO_DEVICE = "None of your devices can run this model now. Try again, or reload the page to see which ones are waiting.";
const subtle = globalThis.crypto.subtle; // undefined on a page without https
const utf8 = (s) => new TextEncoder().encode(s);
const EMPTY = new Uint8Array(0);

export const hex = (bytes) => Array.from(bytes, (b) => b.toString(16).padStart(2, "0")).join("");
export const unbase64 = (s) => Uint8Array.from(atob(s), (c) => c.charCodeAt(0));

function concat(...parts) {
  const out = new Uint8Array(parts.reduce((n, p) => n + p.length, 0));
  let at = 0;
  for (const p of parts) {
    out.set(p, at);
    at += p.length;
  }
  return out;
}

function equal(a, b) {
  let diff = a.length ^ b.length;
  for (let i = 0; i < a.length && i < b.length; i++) diff |= a[i] ^ b[i];
  return diff === 0;
}

const viewOf = (b) => new DataView(b.buffer, b.byteOffset, b.byteLength);
const sha256 = async (b) => new Uint8Array(await subtle.digest("SHA-256", b));

// ---- ChaCha20-Poly1305 (RFC 8439) ----

function quarterRound(x, a, b, c, d) {
  let t;
  x[a] += x[b]; t = x[d] ^ x[a]; x[d] = (t << 16) | (t >>> 16);
  x[c] += x[d]; t = x[b] ^ x[c]; x[b] = (t << 12) | (t >>> 20);
  x[a] += x[b]; t = x[d] ^ x[a]; x[d] = (t << 8) | (t >>> 24);
  x[c] += x[d]; t = x[b] ^ x[c]; x[b] = (t << 7) | (t >>> 25);
}

function chacha20(key, nonce, counter, data) {
  const k = viewOf(key), n = viewOf(nonce), state = new Uint32Array(16);
  state.set([0x61707865, 0x3320646e, 0x79622d32, 0x6b206574]);
  for (let i = 0; i < 8; i++) state[4 + i] = k.getUint32(4 * i, true);
  for (let i = 0; i < 3; i++) state[13 + i] = n.getUint32(4 * i, true);
  const out = new Uint8Array(data.length), x = new Uint32Array(16), block = new Uint8Array(64), view = viewOf(block);
  for (let at = 0; at < data.length; at += 64) {
    state[12] = counter++;
    x.set(state);
    for (let i = 0; i < 10; i++) {
      quarterRound(x, 0, 4, 8, 12); quarterRound(x, 1, 5, 9, 13); quarterRound(x, 2, 6, 10, 14); quarterRound(x, 3, 7, 11, 15);
      quarterRound(x, 0, 5, 10, 15); quarterRound(x, 1, 6, 11, 12); quarterRound(x, 2, 7, 8, 13); quarterRound(x, 3, 4, 9, 14);
    }
    for (let i = 0; i < 16; i++) view.setUint32(4 * i, x[i] + state[i], true);
    for (let i = 0, end = Math.min(64, data.length - at); i < end; i++) out[at + i] = data[at + i] ^ block[i];
  }
  return out;
}

function poly1305(key, message) {
  const P = (1n << 130n) - 5n;
  const number = (b, at) => { const v = viewOf(b); return v.getBigUint64(at, true) + (v.getBigUint64(at + 8, true) << 64n); };
  const r = number(key, 0) & 0x0ffffffc0ffffffc0ffffffc0fffffffn;
  let h = 0n; // the message is always padded to whole blocks (tagOf)
  for (let at = 0; at < message.length; at += 16) h = ((h + number(message, at) + (1n << 128n)) * r) % P;
  h += number(key, 16);
  const tag = new Uint8Array(16);
  for (let i = 0; i < 16; i++, h >>= 8n) tag[i] = Number(h & 255n);
  return tag;
}

function tagOf(key, nonce, aad, ciphertext) {
  const pad = (b) => new Uint8Array(-b.length & 15), lengths = new Uint8Array(16), v = viewOf(lengths);
  v.setUint32(0, aad.length, true);
  v.setUint32(8, ciphertext.length, true);
  return poly1305(chacha20(key, nonce, 0, new Uint8Array(32)), concat(aad, pad(aad), ciphertext, pad(ciphertext), lengths));
}

export function aeadSeal(key, nonce, aad, plaintext) {
  const c = chacha20(key, nonce, 1, plaintext);
  return concat(c, tagOf(key, nonce, aad, c));
}

export function aeadOpen(key, nonce, aad, sealed) {
  const c = sealed.subarray(0, Math.max(0, sealed.length - 16));
  if (sealed.length < 16 || !equal(tagOf(key, nonce, aad, c), sealed.subarray(c.length))) throw new Error("The sealed answer does not open.");
  return chacha20(key, nonce, 1, c);
}

// ---- HPKE base mode, one message (RFC 9180): X25519, HKDF-SHA256, ChaCha20-Poly1305 ----

const KEM = concat(utf8("KEM"), [0, 0x20]), SUITE = concat(utf8("HPKE"), [0, 0x20, 0, 1, 0, 3]);

async function hmac(key, message) {
  const k = await subtle.importKey("raw", key.length ? key : new Uint8Array(32), { name: "HMAC", hash: "SHA-256" }, false, ["sign"]);
  return new Uint8Array(await subtle.sign("HMAC", k, message));
}

const extract = (suite, salt, label, ikm) => hmac(salt, concat(utf8("HPKE-v1"), suite, utf8(label), ikm));

// At most 32 bytes: the first block of HKDF-Expand.
async function expand(suite, prk, label, info, length) {
  return (await hmac(prk, concat([0, length], utf8("HPKE-v1"), suite, utf8(label), info, [1]))).slice(0, length);
}

async function keyAndNonce(dh, enc, recipient, info) {
  const shared = await expand(KEM, await extract(KEM, EMPTY, "eae_prk", dh), "shared_secret", concat(enc, recipient), 32);
  const schedule = concat([0], await extract(SUITE, EMPTY, "psk_id_hash", EMPTY), await extract(SUITE, EMPTY, "info_hash", info));
  const secret = await extract(SUITE, shared, "secret", EMPTY);
  return [await expand(SUITE, secret, "key", schedule, 32), await expand(SUITE, secret, "base_nonce", schedule, 12)];
}

const newPair = () => subtle.generateKey({ name: "X25519" }, false, ["deriveBits"]);
const publicOf = async (pair) => new Uint8Array(await subtle.exportKey("raw", pair.publicKey));

async function agree(pair, publicKey) {
  const other = await subtle.importKey("raw", publicKey, { name: "X25519" }, false, []);
  return new Uint8Array(await subtle.deriveBits({ name: "X25519", public: other }, pair.privateKey, 256));
}

// ---- envelopes (docs/E2E.md, section 3) ----

const REQUEST = concat(utf8("AIGW"), [1, 1]), RESPONSE = concat(utf8("AIGW"), [1, 2]);
const keyId = async (publicKey) => (await sha256(publicKey)).slice(0, 8);

// seal returns the envelope for the device called node, and what open needs for its answer. now is in ms; the two key
// pairs are new for each request (given ones are for the test vectors).
export async function seal(jobKey, node, model, type, body, { now = Date.now(), ephemeral, response } = {}) {
  ephemeral ??= await newPair();
  response ??= await newPair();
  const enc = await publicOf(ephemeral), answerTo = await publicOf(response), contentType = utf8(type), issued = new Uint8Array(8);
  viewOf(issued).setBigUint64(0, BigInt(Math.floor(now / 1000)));
  const head = concat(REQUEST, await keyId(jobKey));
  const [key, nonce] = await keyAndNonce(await agree(ephemeral, jobKey), enc, jobKey, utf8("aigw-sealed-v1 request"));
  const aad = concat(head, utf8(`aigw-req-v1\0${node}\0${model}\0`));
  const plaintext = concat([0], issued, answerTo, [contentType.length], contentType, body);
  return { envelope: concat(head, enc, aeadSeal(key, nonce, aad, plaintext)), enc, response, answerTo };
}

// sealedSize is the length of the envelope that seal makes.
export const sealedSize = (type, body) => 104 + utf8(type).length + body.length;

export async function open(request, envelope) {
  if (envelope.length < 62 || !equal(envelope.subarray(0, 14), concat(RESPONSE, await keyId(request.answerTo)))) {
    throw new Error("This is not the answer to the request.");
  }
  const enc = envelope.slice(14, 46);
  const [key, nonce] = await keyAndNonce(await agree(request.response, enc), enc, request.answerTo, utf8("aigw-sealed-v1 response"));
  const aad = concat(envelope.subarray(0, 14), utf8("aigw-resp-v1\0"), request.enc);
  const plain = aeadOpen(key, nonce, aad, envelope.subarray(46));
  if (plain.length < 2 || plain[0] !== 0 || plain.length < 2 + plain[1]) throw new Error("The sealed answer is malformed.");
  return { type: new TextDecoder().decode(plain.subarray(2, 2 + plain[1])), body: plain.slice(2 + plain[1]) };
}

// ---- the device's signed job key (docs/E2E.md, section 5) ----

export const fingerprint = async (bundle) => hex(await sha256(unbase64(bundle.device.pub)));

// An ECDSA signature as WebCrypto wants it: r and s with 32 bytes each, out of the DER form.
function rawSignature(der) {
  const raw = new Uint8Array(64);
  let at = 2;
  for (const end of [32, 64]) {
    let n = der.slice(at + 2, at + 2 + der[at + 1]);
    at += 2 + der[at + 1];
    if (n.length > 32) n = n.slice(n.length - 32);
    raw.set(n, end - n.length);
  }
  return raw;
}

async function signedBy(device, message, signature) {
  const key = unbase64(device.pub);
  if (device.alg === "ed25519") {
    return subtle.verify("Ed25519", await subtle.importKey("raw", key, "Ed25519", false, ["verify"]), signature, message);
  }
  if (device.alg !== "es256") return false;
  const p256 = await subtle.importKey("spki", key, { name: "ECDSA", namedCurve: "P-256" }, false, ["verify"]);
  return subtle.verify({ name: "ECDSA", hash: "SHA-256" }, p256, rawSignature(signature), message);
}

// checkJobKey returns the public job key of a bundle that is valid at now (in seconds).
export async function checkJobKey(bundle, now = Date.now() / 1000) {
  const { v, kid, pub, iat, exp } = bundle, day = 86400, key = unbase64(pub);
  if ((v !== 1 && v !== 2) || key.length !== 32 || hex(await keyId(key)) !== kid) throw new Error("The device's key is malformed.");
  if (!(iat < exp && exp - iat <= 31 * day && iat - day <= now && now < exp)) throw new Error("The device's key is not valid now. Is the clock right here?");
  if (!await signedBy(bundle.device, utf8(`aigw-jobkey-v${v}\n${kid}\n${pub}\n${iat}\n${exp}`), unbase64(bundle.sig))) {
    throw new Error("The device's key has a wrong signature.");
  }
  return key;
}

// ---- which device: the fingerprint of its first use stays in this browser ----

const PIN = "kinherd.device.";
export const pinOf = (node) => localStorage.getItem(PIN + node);
export const pin = (node, print) => localStorage.setItem(PIN + node, print); // one item each, so two tabs lose nothing
const pinned = (print) => Object.keys(localStorage).some((k) => k.startsWith(PIN) && localStorage.getItem(k) === print);

// choose picks the device to seal to among the hub's entries, best first, like the other clients: when this browser knows
// one of them, by its name or its key, only known ones count, also when their keys fail the check. A known name with
// another key is refused (code "device_changed").
export async function choose(entries, now) {
  const all = await Promise.all(entries.map(async (e) => {
    const expected = pinOf(e.node), d = { node: e.node, known: Boolean(expected) };
    try {
      d.fingerprint = await fingerprint(e.jobKey);
      d.same = expected ? expected === d.fingerprint : pinned(d.fingerprint);
      d.known ||= d.same;
      if (e.price?.credits) throw new Error("This device asks for credits, and this page spends none.");
      d.key = await checkJobKey(e.jobKey, now);
    } catch (err) {
      d.error = err;
    }
    return d;
  }));
  const known = all.filter((d) => d.known), from = known.length ? known : all, valid = from.filter((d) => !d.error);
  const device = known.length ? valid.find((d) => d.same) : valid[0];
  if (device) return device;
  if (valid.length) throw Object.assign(new Error("The key of this device has changed."), { code: "device_changed", device: valid[0] });
  throw from[0]?.error ?? new Error(NO_DEVICE);
}

// chooseOther picks the first device of somebody else whose key is valid. This browser remembers no such device: its owner is
// unknown, so there is nobody to ask whether a new key is right.
export async function chooseOther(entries, now) {
  let wrong;
  for (const { node, jobKey, price } of entries) {
    try {
      return { node, prices: price.credits, key: await checkJobKey(jobKey, now) };
    } catch (err) {
      wrong ??= err;
    }
  }
  throw wrong ?? new Error("Nobody offers this model now. Try again later, or choose another one.");
}
