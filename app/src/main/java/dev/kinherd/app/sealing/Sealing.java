// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.sealing;

import org.bouncycastle.math.ec.rfc7748.X25519;
import org.bouncycastle.math.ec.rfc8032.Ed25519;
import org.json.JSONException;
import org.json.JSONObject;

import java.nio.ByteBuffer;
import java.nio.charset.StandardCharsets;
import java.security.GeneralSecurityException;
import java.security.KeyFactory;
import java.security.MessageDigest;
import java.security.PublicKey;
import java.security.SecureRandom;
import java.security.Signature;
import java.security.interfaces.ECPublicKey;
import java.security.spec.X509EncodedKeySpec;
import java.util.Arrays;
import java.util.Base64;
import java.util.HashMap;
import java.util.Map;

import javax.crypto.Cipher;
import javax.crypto.Mac;
import javax.crypto.spec.IvParameterSpec;
import javax.crypto.spec.SecretKeySpec;

/**
 * End-to-end sealing (docs/E2E.md): HPKE (RFC 9180) base mode, DHKEM(X25519, HKDF-SHA256) / HKDF-SHA256 /
 * ChaCha20-Poly1305, the binary envelope, job key bundles and the node's replay guard.
 *
 * <p>Client side: {@link JobKey#parse} a bundle from {@code /v1/sealing/keys} or a route candidate, {@link JobKey#trust}
 * it against the pinned device fingerprint, {@link #sealRequest}, send the envelope with {@link #CONTENT_TYPE}, and
 * {@link Pending#openResponse} the {@code "sealed"} answer. Node side: {@link #openRequest}, {@link ReplayGuard#check},
 * {@link Request#sealResponse}.
 *
 * <p>X25519 and Ed25519 come from the BouncyCastle subset ({@code :bc-ed25519}), so they work on every API level;
 * HMAC-SHA256 and ChaCha20-Poly1305 from the platform (Conscrypt on Android API 28+, the JDK on the JVM). The app
 * ({@code dev.kinherd.app.sealing.Sealing}) and the client library ({@code dev.kinherd.client.Sealing}) carry
 * identical copies that differ only in the package line (server/sealing's copy test checks it); both run the vectors.
 */
public final class Sealing {
    private Sealing() {}

    public static final String CONTENT_TYPE = "application/aigw-sealed";
    public static final int VERSION = 1, KIND_REQUEST = 1, KIND_RESPONSE = 2, HEADER_LEN = 46, TAG_LEN = 16;
    public static final int MAX_ENVELOPE = 64 << 20;
    public static final long MAX_SKEW_SECONDS = 300;
    private static final byte[] MAGIC = {'A', 'I', 'G', 'W'};
    private static final byte[] INFO_REQUEST = utf8("aigw-sealed-v1 request"), INFO_RESPONSE = utf8("aigw-sealed-v1 response");
    private static final byte[] KEM_SUITE = {'K', 'E', 'M', 0x00, 0x20};
    private static final byte[] HPKE_SUITE = {'H', 'P', 'K', 'E', 0x00, 0x20, 0x00, 0x01, 0x00, 0x03};
    private static final SecureRandom RANDOM = new SecureRandom();

    /** A sealing failure; {@link #code} is the wire error code (docs/E2E.md §7). */
    public static final class SealingException extends Exception {
        public final String code;
        public SealingException(String code, String message) { super(code + ": " + message); this.code = code; }
        /** HTTP status for the code. */
        public int status() {
            switch (code) {
                case "job_key_unknown": case "sealed_replay": return 409;
                case "busy": return 429;
                default: return 400;
            }
        }
    }

    private static SealingException invalid(String m) { return new SealingException("sealed_invalid", m); }

    // ------------------------------------------------------------------------------------------------ HPKE base

    static byte[] hmac(byte[] key, byte[]... parts) {
        try {
            Mac m = Mac.getInstance("HmacSHA256");
            m.init(new SecretKeySpec(key.length == 0 ? new byte[32] : key, "HmacSHA256"));
            for (byte[] p : parts) m.update(p);
            return m.doFinal();
        } catch (GeneralSecurityException e) { throw new IllegalStateException(e); }
    }

    static byte[] expand(byte[] prk, byte[] info, int len) {
        byte[] out = new byte[len], t = new byte[0];
        for (int off = 0, i = 1; off < len; i++) {
            t = hmac(prk, t, info, new byte[]{(byte) i});
            System.arraycopy(t, 0, out, off, Math.min(t.length, len - off));
            off += t.length;
        }
        return out;
    }

    static byte[] labeledExtract(byte[] suite, byte[] salt, String label, byte[] ikm) {
        return hmac(salt, utf8("HPKE-v1"), suite, utf8(label), ikm);
    }

    static byte[] labeledExpand(byte[] suite, byte[] prk, String label, byte[] info, int len) {
        return expand(prk, concat(new byte[]{(byte) (len >> 8), (byte) len}, utf8("HPKE-v1"), suite, utf8(label), info), len);
    }

    /** The X25519 public key of a raw 32-byte private key. */
    public static byte[] x25519Public(byte[] sk) {
        byte[] pk = new byte[32];
        X25519.generatePublicKey(sk, 0, pk, 0);
        return pk;
    }

    /** A fresh X25519 private key (raw 32 bytes). */
    public static byte[] newX25519Key() {
        byte[] sk = new byte[32];
        RANDOM.nextBytes(sk);
        return sk;
    }

    static byte[] dh(byte[] sk, byte[] pk) throws SealingException {
        byte[] out = new byte[32];
        if (pk.length != 32 || !X25519.calculateAgreement(sk, 0, pk, 0, out, 0)) throw invalid("bad X25519 public key");
        return out;
    }

    /** RFC 9180 §7.1.3 DeriveKeyPair for X25519: the private key. */
    static byte[] deriveKeyPair(byte[] ikm) {
        return labeledExpand(KEM_SUITE, labeledExtract(KEM_SUITE, new byte[0], "dkp_prk", ikm), "sk", new byte[0], 32);
    }

    private static byte[] sharedSecret(byte[] dh, byte[] enc, byte[] pkR) {
        return labeledExpand(KEM_SUITE, labeledExtract(KEM_SUITE, new byte[0], "eae_prk", dh), "shared_secret", concat(enc, pkR), 32);
    }

    /** One direction of an HPKE base-mode context. */
    static final class Context {
        final byte[] key, baseNonce;
        long seq;

        Context(byte[] shared, byte[] info) {
            byte[] ksc = concat(new byte[]{0}, labeledExtract(HPKE_SUITE, new byte[0], "psk_id_hash", new byte[0]),
                    labeledExtract(HPKE_SUITE, new byte[0], "info_hash", info));
            byte[] secret = labeledExtract(HPKE_SUITE, shared, "secret", new byte[0]);
            key = labeledExpand(HPKE_SUITE, secret, "key", ksc, 32);
            baseNonce = labeledExpand(HPKE_SUITE, secret, "base_nonce", ksc, 12);
        }

        private byte[] nonce() {
            byte[] n = baseNonce.clone();
            for (int i = 0; i < 8; i++) n[11 - i] ^= (byte) (seq >>> (8 * i));
            return n;
        }

        byte[] seal(byte[] aad, byte[] pt) {
            try {
                byte[] ct = aead(Cipher.ENCRYPT_MODE, key, nonce(), aad, pt);
                seq++;
                return ct;
            } catch (GeneralSecurityException e) { throw new IllegalStateException("ChaCha20-Poly1305 unavailable", e); }
        }

        byte[] open(byte[] aad, byte[] ct) throws SealingException {
            try {
                byte[] pt = aead(Cipher.DECRYPT_MODE, key, nonce(), aad, ct);
                seq++;
                return pt;
            } catch (GeneralSecurityException e) { throw invalid("the envelope does not open"); }
        }
    }

    private static Cipher chacha() throws GeneralSecurityException {
        try {
            return Cipher.getInstance("ChaCha20/Poly1305/NoPadding"); // Android (Conscrypt)
        } catch (GeneralSecurityException e) {
            return Cipher.getInstance("ChaCha20-Poly1305"); // JDK 11+
        }
    }

    private static byte[] aead(int mode, byte[] key, byte[] nonce, byte[] aad, byte[] in) throws GeneralSecurityException {
        Cipher c = chacha();
        c.init(mode, new SecretKeySpec(key, "ChaCha20"), new IvParameterSpec(nonce));
        c.updateAAD(aad);
        return c.doFinal(in);
    }

    /** SetupBaseS with a given ephemeral private key: {enc, context}. */
    static Object[] setupS(byte[] pkR, byte[] info, byte[] skE) throws SealingException {
        byte[] enc = x25519Public(skE);
        return new Object[]{enc, new Context(sharedSecret(dh(skE, pkR), enc, pkR), info)};
    }

    static Context setupR(byte[] enc, byte[] skR, byte[] info) throws SealingException {
        return new Context(sharedSecret(dh(skR, enc), enc, x25519Public(skR)), info);
    }

    // ------------------------------------------------------------------------------------------------ envelope

    /** The 16-hex id of an X25519 public key (first 8 bytes of its SHA-256). */
    public static String keyId(byte[] pub) { return hex(Arrays.copyOf(sha256(pub), 8)); }

    /** What a request's AAD binds it to: node name, model id and (direct calls) the ticket's jti. */
    public static final class Binding {
        public final String node, model, jti;
        public Binding(String node, String model, String jti) { this.node = node; this.model = model; this.jti = jti == null ? "" : jti; }

        byte[] aad(byte[] header14) throws SealingException {
            if ((node + model + jti).indexOf('\0') >= 0) throw invalid("binding fields must not contain NUL");
            return concat(header14, utf8("aigw-req-v1\0" + node + "\0" + model + "\0" + jti));
        }
    }

    private static byte[] respAAD(byte[] header14, byte[] reqEnc) { return concat(header14, utf8("aigw-resp-v1\0"), reqEnc); }

    private static byte[] checkCT(String ct) throws SealingException {
        if (ct == null || ct.isEmpty() || ct.length() > 255) throw invalid("content type: 1-255 characters");
        for (int i = 0; i < ct.length(); i++) if (ct.charAt(i) < 0x20 || ct.charAt(i) > 0x7e) throw invalid("content type: printable ASCII only");
        return ct.getBytes(StandardCharsets.US_ASCII);
    }

    private static byte[] header(int kind, byte[] pub, byte[] enc) {
        return concat(MAGIC, new byte[]{VERSION, (byte) kind}, Arrays.copyOf(sha256(pub), 8), enc);
    }

    /** The clear part of an envelope (what the hub checks). */
    public static final class Header {
        public final int kind;
        public final String kid;
        final byte[] enc;
        Header(int kind, String kid, byte[] enc) { this.kind = kind; this.kid = kid; this.enc = enc; }
    }

    public static Header parseHeader(byte[] env) throws SealingException {
        if (env.length < HEADER_LEN + TAG_LEN || !Arrays.equals(Arrays.copyOf(env, 4), MAGIC)) throw invalid("not an aigw-sealed envelope");
        if (env.length > MAX_ENVELOPE) throw invalid("envelope too large");
        if (env[4] != VERSION) throw invalid("unsupported envelope version " + env[4]);
        if (env[5] != KIND_REQUEST && env[5] != KIND_RESPONSE) throw invalid("unknown envelope kind");
        return new Header(env[5], hex(Arrays.copyOfRange(env, 6, 14)), Arrays.copyOfRange(env, 14, 46));
    }

    /** Whether a Content-Type header names a sealed body (parameters ignored). */
    public static boolean isContentType(String v) {
        if (v == null) return false;
        int semi = v.indexOf(';');
        return (semi < 0 ? v : v.substring(0, semi)).trim().equalsIgnoreCase(CONTENT_TYPE);
    }

    /** A sealed request and the state that opens its answer. */
    public static final class Sealed {
        public final byte[] envelope;
        public final Pending pending;
        Sealed(byte[] envelope, Pending pending) { this.envelope = envelope; this.pending = pending; }
    }

    /** An opened message: its content type and body. */
    public static final class Opened {
        public final String contentType;
        public final byte[] body;
        Opened(String contentType, byte[] body) { this.contentType = contentType; this.body = body; }
    }

    /** The client's per-request response key: opens exactly the answer to that request. */
    public static final class Pending {
        private final byte[] rkSk, reqEnc;
        Pending(byte[] rkSk, byte[] reqEnc) { this.rkSk = rkSk; this.reqEnc = reqEnc; }

        public Opened openResponse(byte[] env) throws SealingException {
            Header h = parseHeader(env);
            if (h.kind != KIND_RESPONSE || !h.kid.equals(keyId(x25519Public(rkSk)))) throw invalid("not the answer to this request");
            byte[] pt = setupR(h.enc, rkSk, INFO_RESPONSE).open(respAAD(Arrays.copyOf(env, 14), reqEnc), Arrays.copyOfRange(env, HEADER_LEN, env.length));
            if (pt.length < 2 || pt[0] != 0 || pt.length < 2 + (pt[1] & 0xff)) throw invalid("malformed response plaintext");
            int n = pt[1] & 0xff;
            return new Opened(new String(pt, 2, n, StandardCharsets.US_ASCII), Arrays.copyOfRange(pt, 2 + n, pt.length));
        }

        /** Opens a JSON answer ({@code {"sealed": "<base64>", …}}) and returns the node's JSON body inside. */
        public JSONObject openAnswer(JSONObject answer) throws SealingException {
            String s = answer.optString("sealed", null);
            if (s == null) throw invalid("the answer carries no sealed body");
            byte[] env;
            try { env = Base64.getDecoder().decode(s); } catch (IllegalArgumentException e) { throw invalid("sealed is not base64"); }
            try {
                return new JSONObject(new String(openResponse(env).body, StandardCharsets.UTF_8));
            } catch (JSONException e) { throw invalid("the sealed body is not JSON"); }
        }
    }

    /** Seals {@code body} to a node's job key, bound to {@code b}, issued at {@code nowSec}. */
    public static Sealed sealRequest(byte[] jobPub, Binding b, String contentType, byte[] body, long nowSec) throws SealingException {
        return sealRequest(jobPub, b, contentType, body, nowSec, newX25519Key(), newX25519Key());
    }

    /** As above with fixed ephemeral and response keys: test vectors only. */
    static Sealed sealRequest(byte[] jobPub, Binding b, String contentType, byte[] body, long nowSec, byte[] skE, byte[] rkSk) throws SealingException {
        if (jobPub == null || jobPub.length != 32) throw invalid("job key: 32 bytes");
        byte[] ct = checkCT(contentType);
        Object[] s = setupS(jobPub, INFO_REQUEST, skE);
        byte[] enc = (byte[]) s[0];
        byte[] h = header(KIND_REQUEST, jobPub, enc);
        byte[] pt = concat(new byte[]{0}, ByteBuffer.allocate(8).putLong(nowSec).array(), x25519Public(rkSk), new byte[]{(byte) ct.length}, ct, body);
        byte[] env = concat(h, ((Context) s[1]).seal(b.aad(Arrays.copyOf(h, 14)), pt));
        if (env.length > MAX_ENVELOPE) throw invalid("envelope too large");
        return new Sealed(env, new Pending(rkSk, enc));
    }

    /** The node's job keys (current, and the previous one until it expires). */
    public interface KeyRing {
        /** The raw X25519 private key with this kid, or null. */
        byte[] jobPrivate(String kid);
    }

    /** An opened request on the node. */
    public static final class Request {
        public final String contentType;
        public final long issuedAt;
        public final byte[] body;
        final byte[] enc, rk;
        Request(String contentType, long issuedAt, byte[] body, byte[] enc, byte[] rk) {
            this.contentType = contentType; this.issuedAt = issuedAt; this.body = body; this.enc = enc; this.rk = rk;
        }

        public byte[] sealResponse(String contentType, byte[] body) throws SealingException { return sealResponse(contentType, body, newX25519Key()); }

        byte[] sealResponse(String contentType, byte[] body, byte[] skE) throws SealingException {
            byte[] ct = checkCT(contentType);
            Object[] s = setupS(rk, INFO_RESPONSE, skE);
            byte[] h = header(KIND_RESPONSE, rk, (byte[]) s[0]);
            return concat(h, ((Context) s[1]).seal(respAAD(Arrays.copyOf(h, 14), enc), concat(new byte[]{0, (byte) ct.length}, ct, body)));
        }
    }

    /** Opens a request envelope addressed to one of {@code keys}, checking the binding (not freshness: ReplayGuard). */
    public static Request openRequest(KeyRing keys, Binding b, byte[] env) throws SealingException {
        Header h = parseHeader(env);
        if (h.kind != KIND_REQUEST) throw invalid("not a request envelope");
        byte[] sk = keys.jobPrivate(h.kid);
        if (sk == null) throw new SealingException("job_key_unknown", "sealed to job key " + h.kid + ", which this node does not hold");
        byte[] pt = setupR(h.enc, sk, INFO_REQUEST).open(b.aad(Arrays.copyOf(env, 14)), Arrays.copyOfRange(env, HEADER_LEN, env.length));
        if (pt.length < 42 || pt[0] != 0 || pt.length < 42 + (pt[41] & 0xff)) throw invalid("malformed request plaintext");
        int n = pt[41] & 0xff;
        String ct = new String(pt, 42, n, StandardCharsets.US_ASCII);
        checkCT(ct);
        return new Request(ct, ByteBuffer.wrap(pt, 1, 8).getLong(), Arrays.copyOfRange(pt, 42 + n, pt.length), h.enc, Arrays.copyOfRange(pt, 9, 41));
    }

    /**
     * Freshness (|now − iat| ≤ 300 s, and iat ≥ {@link #notBefore}) and one use per encapsulated key until iat + 600 s.
     * An entry is forgotten only once that lifetime has passed on both clocks: on the guard's own monotonic clock,
     * counted from the moment the request was accepted, so a forward step of the wall clock (NTP, a bad RTC) does not
     * sweep it; and on the wall clock ({@code nowSec}), so a clock set back keeps it while it could pass the freshness
     * check again (the hub's server/sealing/replay.go). Entries expire in order (a priority queue on the monotonic
     * expiry), so a full guard never scans. Thread-safe.
     */
    public static final class ReplayGuard {
        private final int max;
        /** enc → {monotonic expiry ms, wall expiry s}. */
        private final Map<String, long[]> seen = new HashMap<>();
        private final java.util.PriorityQueue<Object[]> expiry = new java.util.PriorityQueue<>((a, b) -> Long.compare((Long) a[0], (Long) b[0]));
        private final java.util.function.LongSupplier elapsedMs;
        /** Requests issued before this (unix seconds) are stale; 0 = no bound. */
        public volatile long notBefore;
        public ReplayGuard(int max) { this(max, () -> System.nanoTime() / 1_000_000L); }

        /** @param elapsedMs a monotonic clock in ms (any origin); never the wall clock. On Android: elapsedRealtime. */
        public ReplayGuard(int max, java.util.function.LongSupplier elapsedMs) {
            this.max = max > 0 ? max : 65536;
            this.elapsedMs = elapsedMs;
        }

        public synchronized void check(Request r, long nowSec) throws SealingException {
            long d = nowSec - r.issuedAt;
            if (d > MAX_SKEW_SECONDS || d < -MAX_SKEW_SECONDS) throw new SealingException("sealed_stale", "request issued " + d + " s from the node's clock");
            if (notBefore > 0 && r.issuedAt < notBefore) throw new SealingException("sealed_stale", "request issued before this node started");
            long el = elapsedMs.getAsLong();
            while (!expiry.isEmpty() && el >= (Long) expiry.peek()[0]) {
                Object[] e = expiry.poll();
                long[] cur = seen.get((String) e[1]);
                if (cur == null || cur[0] != (Long) e[0]) continue; // superseded
                long leftMs = (cur[1] - nowSec) * 1000;
                if (leftMs > 0) { // the wall clock is behind: keep it until it is past iat + 600 s
                    cur[0] = el + leftMs;
                    expiry.add(new Object[]{cur[0], e[1]});
                    continue;
                }
                seen.remove((String) e[1]);
            }
            String k = hex(r.enc);
            if (seen.containsKey(k)) throw new SealingException("sealed_replay", "this request was already received");
            if (seen.size() >= max) throw new SealingException("busy", "too many sealed requests in the replay window");
            long wall = r.issuedAt + 2 * MAX_SKEW_SECONDS;
            long until = el + (wall - nowSec) * 1000; // iat + 600 s, as time left from now
            seen.put(k, new long[]{until, wall});
            expiry.add(new Object[]{until, k});
        }
    }

    // ------------------------------------------------------------------------------------------------ job keys

    /** The byte string a device key signs for a v1 bundle. */
    public static byte[] jobKeyMessage(String kid, String pub, long iat, long exp) { return jobKeyMessage(1, kid, pub, iat, exp); }

    /**
     * The byte string a device key signs for a bundle of version {@code v}: 1 (a node's own job key) or 2 (a per-buyer
     * job key, docs/E2E.md §3 "Per-buyer keys"; same fields, the version is part of what is signed).
     */
    public static byte[] jobKeyMessage(int v, String kid, String pub, long iat, long exp) {
        return utf8("aigw-jobkey-v" + v + "\n" + kid + "\n" + pub + "\n" + iat + "\n" + exp);
    }

    /** The 20-hex form people compare ("7c1e 0a59 d3b2 6f84 91ac"). */
    public static String shortFingerprint(String fp) {
        StringBuilder b = new StringBuilder();
        for (int i = 0; i < 20; i += 4) b.append(i == 0 ? "" : " ").append(fp, i, i + 4);
        return b.toString();
    }

    /** A node's signed job key bundle (hello "jobKey", {@code /v1/sealing/keys}, route candidates). */
    public static final class JobKey {
        public final String kid, pubB64, alg;
        public final byte[] pub, devicePub, sig;
        public final long iat, exp;
        /** Bundle version: 1, or 2 for a per-buyer key. */
        public final int v;
        public final JSONObject json;

        private JobKey(JSONObject o) throws SealingException {
            try {
                v = o.getInt("v");
                if (v != 1 && v != 2) throw invalid("job key: unsupported version");
                JSONObject d = o.getJSONObject("device");
                kid = o.getString("kid"); pubB64 = o.getString("pub"); alg = d.getString("alg");
                iat = o.getLong("iat"); exp = o.getLong("exp");
                pub = Base64.getDecoder().decode(pubB64);
                devicePub = Base64.getDecoder().decode(d.getString("pub"));
                sig = Base64.getDecoder().decode(o.getString("sig"));
                json = o;
            } catch (JSONException | IllegalArgumentException e) { throw invalid("job key: malformed (" + e.getMessage() + ")"); }
        }

        public static JobKey parse(JSONObject o) throws SealingException { return new JobKey(o); }

        /** Full device fingerprint: hex SHA-256 of the device public key bytes. */
        public String fingerprint() { return hex(sha256(devicePub)); }

        /**
         * Kid, lifetime and the device signature only. The bundle is self-signed, so this proves nothing about which
         * device holds it: clients use {@link #trust}.
         */
        public void validate(long nowSec) throws SealingException {
            if (pub.length != 32 || !kid.equals(keyId(pub))) throw invalid("job key: kid does not match pub");
            if (exp <= iat || exp - iat > 31L * 86400) throw invalid("job key: lifetime must be 1 s … 31 days");
            if (nowSec < iat - 86400 || nowSec >= exp) throw new SealingException("job_key_unknown", "job key " + kid + " expired or not yet valid");
            byte[] msg = jobKeyMessage(v, kid, pubB64, iat, exp);
            boolean ok;
            switch (alg) {
                case "ed25519":
                    ok = devicePub.length == 32 && sig.length == 64 && Ed25519.verify(sig, 0, devicePub, 0, msg, 0, msg.length);
                    break;
                case "es256":
                    try {
                        PublicKey k = KeyFactory.getInstance("EC").generatePublic(new X509EncodedKeySpec(devicePub));
                        if (!(k instanceof ECPublicKey) || !isP256(((ECPublicKey) k).getParams()))
                            throw invalid("job key: es256 needs a P-256 key");
                        Signature s = Signature.getInstance("SHA256withECDSA");
                        s.initVerify(k);
                        s.update(msg);
                        ok = s.verify(sig);
                    } catch (GeneralSecurityException e) { ok = false; }
                    break;
                default:
                    throw invalid("job key: unknown device alg " + alg);
            }
            if (!ok) throw invalid("job key: bad device signature");
        }

        /** Proof of possession v2 (docs/E2E.md §2): the device key's signature over the hub's name, nonce and this kid. */
        public void verifyProof(String hub, String nonce, String sigB64) throws SealingException {
            if (nonce == null || nonce.isEmpty() || hub == null || hub.isEmpty() || hub.indexOf('\n') >= 0) throw invalid("no hub name or nonce");
            byte[] s;
            try { s = Base64.getDecoder().decode(sigB64); } catch (IllegalArgumentException e) { throw invalid("proof is not base64"); }
            checkProof(proofMessage(hub, nonce, kid), s);
        }

        /** Proof of possession of a per-buyer device key: its signature over {@link #buyerProofMessage}. */
        public void verifyBuyerProof(String hub, String nonce, String buyer, String sigB64) throws SealingException {
            if (nonce == null || nonce.isEmpty() || hub == null || hub.isEmpty() || hub.indexOf('\n') >= 0 || buyer == null || buyer.isEmpty())
                throw invalid("no hub name, nonce or buyer");
            byte[] s;
            try { s = Base64.getDecoder().decode(sigB64); } catch (IllegalArgumentException e) { throw invalid("proof is not base64"); }
            checkProof(buyerProofMessage(hub, nonce, buyer, kid), s);
        }

        private void checkProof(byte[] msg, byte[] s) throws SealingException {
            boolean ok;
            if ("ed25519".equals(alg)) {
                ok = devicePub.length == 32 && s.length == 64 && Ed25519.verify(s, 0, devicePub, 0, msg, 0, msg.length);
            } else {
                try {
                    PublicKey k = KeyFactory.getInstance("EC").generatePublic(new X509EncodedKeySpec(devicePub));
                    if (!(k instanceof ECPublicKey) || !isP256(((ECPublicKey) k).getParams())) throw invalid("job key: es256 needs a P-256 key");
                    Signature sv = Signature.getInstance("SHA256withECDSA");
                    sv.initVerify(k);
                    sv.update(msg);
                    ok = sv.verify(s);
                } catch (GeneralSecurityException e) { ok = false; }
            }
            if (!ok) throw invalid("bad proof of possession");
        }

        /**
         * The client's check before sealing: {@link #validate}, then the device fingerprint must match {@code pin}
         * (hex, spaces/colons ignored, at least the 20 digits of the short form). Fails closed: with no pin it throws
         * {@code job_key_unpinned} unless {@code allowUnpinned} is set as an explicit trust-on-first-use choice, and
         * then the caller must store the returned fingerprint as the node's pin. A pin always wins over TOFU.
         */
        public String trust(long nowSec, String pin, boolean allowUnpinned) throws SealingException {
            validate(nowSec);
            String got = fingerprint();
            if (pin == null || pin.trim().isEmpty()) {
                if (!allowUnpinned) throw new SealingException("job_key_unpinned", "no pinned device fingerprint for this node (pin the one that your own device shows; a stranger's can only be "
                        + "trusted on first use. A device pinned before may be offline, or back under a new name after it was installed again)");
                return got;
            }
            String want = pin.replace(" ", "").replace(":", "").toLowerCase(java.util.Locale.ROOT);
            if (want.length() < 20 || want.length() > got.length()
                    || !MessageDigest.isEqual(utf8(got.substring(0, want.length())), utf8(want)))
                throw new SealingException("job_key_mismatch", "the node's device key " + shortFingerprint(got) + " is not the pinned one");
            return got;
        }
    }

    /**
     * The byte string a node signs with its device key to answer the welcome's {@code sealingNonce} (v2: bound to the
     * welcome's hub name; v1 proofs are refused).
     */
    public static byte[] proofMessage(String hub, String nonce, String kid) { return utf8("aigw-device-pop-v2\n" + hub + "\n" + nonce + "\n" + kid); }

    /**
     * The byte string a node signs with the device key it derived for one buyer pseudonym, answering the hub's
     * {@code jobKeyFor} (docs/E2E.md §3, "Per-buyer keys").
     */
    public static byte[] buyerProofMessage(String hub, String nonce, String buyer, String kid) {
        return utf8("aigw-buyer-pop-v1\n" + hub + "\n" + nonce + "\n" + buyer + "\n" + kid);
    }

    private static final java.math.BigInteger P256_P = new java.math.BigInteger("FFFFFFFF00000001000000000000000000000000FFFFFFFFFFFFFFFFFFFFFFFF", 16),
            P256_N = new java.math.BigInteger("FFFFFFFF00000000FFFFFFFFFFFFFFFFBCE6FAADA7179E84F3B9CAC2FC632551", 16),
            P256_B = new java.math.BigInteger("5AC635D8AA3A93E7B3EBBD55769886BC651D06B0CC53B0F63BCE3C3E27D2604B", 16);

    /** Whether the parameters are exactly NIST P-256 (secp256r1): field prime, b and group order. */
    static boolean isP256(java.security.spec.ECParameterSpec p) {
        return p != null && p.getCurve().getField() instanceof java.security.spec.ECFieldFp
                && ((java.security.spec.ECFieldFp) p.getCurve().getField()).getP().equals(P256_P)
                && p.getCurve().getB().equals(P256_B) && p.getOrder().equals(P256_N) && p.getCofactor() == 1;
    }

    /** A device signing key for bundles (node side): Ed25519 in software, or an es256 Keystore key. */
    public interface DeviceSigner {
        String alg();
        /** Raw 32 bytes (ed25519) or DER SubjectPublicKeyInfo (es256). */
        byte[] publicKey();
        byte[] sign(byte[] msg) throws GeneralSecurityException;
    }

    /** An Ed25519 device key from a 32-byte seed. */
    public static DeviceSigner ed25519Signer(byte[] seed) {
        byte[] pk = new byte[32];
        Ed25519.generatePublicKey(seed, 0, pk, 0);
        return new DeviceSigner() {
            public String alg() { return "ed25519"; }
            public byte[] publicKey() { return pk.clone(); }
            public byte[] sign(byte[] msg) { byte[] s = new byte[64]; Ed25519.sign(seed, 0, msg, 0, msg.length, s, 0); return s; }
        };
    }

    /** Builds a signed v1 bundle for an X25519 job key (node side). */
    public static JSONObject signJobKey(byte[] jobPub, DeviceSigner device, long iat, long exp) throws GeneralSecurityException {
        return signJobKey(1, jobPub, device, iat, exp);
    }

    /** Builds a signed bundle of version {@code v} (1, or 2 for a per-buyer key) for an X25519 job key (node side). */
    public static JSONObject signJobKey(int v, byte[] jobPub, DeviceSigner device, long iat, long exp) throws GeneralSecurityException {
        String pub = Base64.getEncoder().encodeToString(jobPub), kid = keyId(jobPub);
        try {
            return new JSONObject().put("v", v).put("kid", kid).put("pub", pub).put("iat", iat).put("exp", exp)
                    .put("device", new JSONObject().put("alg", device.alg()).put("pub", Base64.getEncoder().encodeToString(device.publicKey())))
                    .put("sig", Base64.getEncoder().encodeToString(device.sign(jobKeyMessage(v, kid, pub, iat, exp))));
        } catch (JSONException e) { throw new IllegalStateException(e); }
    }

    // ------------------------------------------------------------------------------------------------ helpers

    static byte[] utf8(String s) { return s.getBytes(StandardCharsets.UTF_8); }

    static byte[] sha256(byte[] b) {
        try { return MessageDigest.getInstance("SHA-256").digest(b); } catch (GeneralSecurityException e) { throw new IllegalStateException(e); }
    }

    static byte[] concat(byte[]... parts) {
        int n = 0;
        for (byte[] p : parts) n += p.length;
        byte[] out = new byte[n];
        int off = 0;
        for (byte[] p : parts) { System.arraycopy(p, 0, out, off, p.length); off += p.length; }
        return out;
    }

    static String hex(byte[] b) {
        StringBuilder s = new StringBuilder(b.length * 2);
        for (byte x : b) s.append(Character.forDigit((x >> 4) & 0xf, 16)).append(Character.forDigit(x & 0xf, 16));
        return s.toString();
    }

    static byte[] unhex(String s) {
        byte[] b = new byte[s.length() / 2];
        for (int i = 0; i < b.length; i++) b[i] = (byte) Integer.parseInt(s.substring(2 * i, 2 * i + 2), 16);
        return b;
    }
}
