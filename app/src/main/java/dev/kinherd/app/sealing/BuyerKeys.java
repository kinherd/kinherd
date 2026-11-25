// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.sealing;

import org.json.JSONException;
import org.json.JSONObject;

import java.security.GeneralSecurityException;
import java.security.SecureRandom;
import java.util.Base64;
import java.util.LinkedHashMap;
import java.util.Map;
import java.util.function.LongSupplier;
import java.util.regex.Pattern;

import javax.crypto.Mac;
import javax.crypto.spec.SecretKeySpec;

/**
 * Per-buyer keys (docs/E2E.md §3, "Per-buyer keys"): for each buyer pseudonym the hub names, this node shows a device
 * key and job keys of their own, so buyers who compare what they were given find nothing in common. Nothing is stored
 * per buyer: the Ed25519 device seed is HMAC-SHA256(long-term secret, "kinherd-buyer-device-v1" 0x00 pseudonym),
 * computed by {@link Secret} (a non-exportable Keystore HMAC key, or software for a node whose device key is a
 * software seed), and the X25519 job key of period p is HMAC-SHA256(job secret, "kinherd-buyer-job-v1" 0x00
 * pseudonym 0x00 p) with a job secret made fresh for this process, so a restart never reuses a job key (the replay
 * cache is per process). Each buyer has its own phase ({@link #phase}, from the job secret), so the bundles' iat and
 * exp have nothing in common between buyers: period p starts at process start − phase + p · 7 days and its key is
 * valid 8 days. The same rules as
 * the Go reference ({@code server/sealing/buyer.go}); at most {@code max} buyers' keys are cached.
 */
public final class BuyerKeys {
    public static final long PERIOD = 7L * 86400, LIFETIME = 8L * 86400;
    public static final int DEFAULT_CACHE = 256;
    private static final Pattern BUYER = Pattern.compile("[a-z0-9]{16,64}");

    /** The long-term secret: HMAC-SHA256 of a message under a key that never leaves it. */
    public interface Secret {
        byte[] hmac(byte[] msg) throws GeneralSecurityException;
    }

    /** A software secret (the device seed of a software device key; tests). */
    public static Secret software(byte[] key) {
        byte[] k = key.clone();
        return msg -> hmacSha256(k, msg);
    }

    private final Secret secret;
    private final byte[] jobSecret = new byte[32];
    private final long start;
    private final LongSupplier nowSec;
    private final int max;
    private final LinkedHashMap<String, Keys> cache;

    private static final class Keys {
        long origin; // start of period 0: the process start minus the buyer's phase
        Sealing.DeviceSigner dev;
        long period = -1;
        byte[] cur, prev;
        JSONObject bundle;
    }

    public BuyerKeys(Secret secret, LongSupplier nowSec, int max) {
        this.secret = secret;
        this.nowSec = nowSec;
        this.start = nowSec.getAsLong();
        this.max = max <= 0 ? DEFAULT_CACHE : max;
        new SecureRandom().nextBytes(jobSecret);
        this.cache = new LinkedHashMap<String, Keys>(16, 0.75f, true) { // access order: the eldest is the least recently used
            @Override protected boolean removeEldestEntry(Map.Entry<String, Keys> e) { return size() > BuyerKeys.this.max; }
        };
    }

    public static boolean validBuyer(String b) { return b != null && BUYER.matcher(b).matches(); }

    static byte[] hmacSha256(byte[] key, byte[] msg) throws GeneralSecurityException {
        Mac m = Mac.getInstance("HmacSHA256");
        m.init(new SecretKeySpec(key, "HmacSHA256"));
        return m.doFinal(msg);
    }

    /** The device seed for one buyer (exposed for the cross-implementation test). */
    static byte[] deviceSeed(Secret secret, String buyer) throws GeneralSecurityException {
        return secret.hmac(Sealing.utf8("kinherd-buyer-device-v1\0" + buyer));
    }

    /** The job key seed for one buyer and period. */
    static byte[] jobSeed(byte[] jobSecret, String buyer, long period) throws GeneralSecurityException {
        return hmacSha256(jobSecret, Sealing.utf8("kinherd-buyer-job-v1\0" + buyer + "\0" + period));
    }

    /**
     * The buyer's period offset in seconds: the first 8 bytes of HMAC-SHA256(job secret, "kinherd-buyer-phase-v1" 0x00
     * pseudonym) as an unsigned big-endian integer, modulo {@link #PERIOD}.
     */
    static long phase(byte[] jobSecret, String buyer) throws GeneralSecurityException {
        byte[] h = hmacSha256(jobSecret, Sealing.utf8("kinherd-buyer-phase-v1\0" + buyer));
        return Long.remainderUnsigned(java.nio.ByteBuffer.wrap(h, 0, 8).getLong(), PERIOD);
    }

    private static long period(long origin, long now) { return now < origin ? 0 : (now - origin) / PERIOD; }

    private Keys entry(String buyer) throws GeneralSecurityException {
        if (!validBuyer(buyer)) throw new GeneralSecurityException("malformed buyer pseudonym");
        Keys e = cache.get(buyer);
        if (e == null) {
            e = new Keys();
            e.dev = Sealing.ed25519Signer(deviceSeed(secret, buyer));
            e.origin = start - phase(jobSecret, buyer);
            cache.put(buyer, e);
        }
        long p = period(e.origin, nowSec.getAsLong());
        if (e.period != p) {
            e.cur = jobSeed(jobSecret, buyer, p);
            e.prev = p > 0 ? jobSeed(jobSecret, buyer, p - 1) : null;
            long iat = e.origin + p * PERIOD;
            e.bundle = Sealing.signJobKey(2, Sealing.x25519Public(e.cur), e.dev, iat, iat + LIFETIME);
            e.period = p;
        }
        return e;
    }

    /** The v2 bundle for buyer in the current period. */
    public synchronized JSONObject bundle(String buyer) throws GeneralSecurityException { return entry(buyer).bundle; }

    /** Buyer's device key's signature over {@link Sealing#buyerProofMessage}, base64. */
    public synchronized String proof(String hub, String nonce, String buyer, String kid) throws GeneralSecurityException {
        return Base64.getEncoder().encodeToString(entry(buyer).dev.sign(Sealing.buyerProofMessage(hub, nonce, buyer, kid)));
    }

    /**
     * The hub's {@code jobKeyFor} answered: {@code {"type":"buyerJobKey","buyer","nonce","jobKey","sig"}}, or with
     * {@code "error"} when there is no key for that pseudonym.
     */
    public String answer(String hub, String buyer, String nonce) {
        try {
            JSONObject a = new JSONObject().put("type", "buyerJobKey").put("buyer", buyer == null ? "" : buyer);
            if (nonce != null && !nonce.isEmpty()) a.put("nonce", nonce);
            try {
                if (nonce == null || nonce.isEmpty() || hub == null || hub.isEmpty()) throw new GeneralSecurityException("no nonce or hub name");
                JSONObject b = bundle(buyer);
                a.put("jobKey", b).put("sig", proof(hub, nonce, buyer, b.getString("kid")));
            } catch (GeneralSecurityException | RuntimeException e) {
                a.remove("jobKey");
                a.put("error", String.valueOf(e.getMessage()));
            }
            return a.toString();
        } catch (JSONException e) { throw new IllegalStateException(e); }
    }

    /** The key ring of one buyer: its current job key and, for the first day of a period, the previous one. */
    public Sealing.KeyRing ring(String buyer) {
        return kid -> {
            synchronized (BuyerKeys.this) {
                Keys e;
                try { e = entry(buyer); } catch (GeneralSecurityException ex) { return null; }
                long now = nowSec.getAsLong();
                if (kid.equals(Sealing.keyId(Sealing.x25519Public(e.cur)))) return e.cur;
                if (e.prev != null && now < e.origin + (e.period - 1) * PERIOD + LIFETIME && kid.equals(Sealing.keyId(Sealing.x25519Public(e.prev)))) return e.prev;
                return null;
            }
        };
    }

    /** How many buyers' keys are cached now (tests). */
    synchronized int cached() { return cache.size(); }
}
