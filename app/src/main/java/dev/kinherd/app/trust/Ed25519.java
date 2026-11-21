// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.trust;

import java.security.MessageDigest;
import java.security.NoSuchAlgorithmException;
import java.util.Base64;
import java.util.Locale;

/**
 * Ed25519 (RFC 8032, pure) over BouncyCastle's lightweight {@code org.bouncycastle.math.ec.rfc8032.Ed25519}: pure
 * Java, constant-time, no JCA provider needed, so it runs on API 30 and on the 32-bit TV (the platform's JCA only
 * has Ed25519 from API 33). Only the classes it needs are packaged (module :bc-ed25519, shared with :client).
 */
public final class Ed25519 {
    public static final int PUBLIC_KEY_SIZE = 32, SIGNATURE_SIZE = 64, SEED_SIZE = 32;

    private Ed25519() {}

    /** True when {@code sig} is a valid signature of {@code msg} by {@code publicKey}; false for any malformed input. */
    public static boolean verify(byte[] publicKey, byte[] msg, byte[] sig) {
        if (publicKey == null || publicKey.length != PUBLIC_KEY_SIZE || sig == null || sig.length != SIGNATURE_SIZE || msg == null) return false;
        try { return org.bouncycastle.math.ec.rfc8032.Ed25519.verify(sig, 0, publicKey, 0, msg, 0, msg.length); }
        catch (RuntimeException e) { return false; }
    }

    /** Public key of a 32-byte seed (used by tests and tools; the node never holds a private key). */
    public static byte[] publicKey(byte[] seed) {
        byte[] pk = new byte[PUBLIC_KEY_SIZE];
        org.bouncycastle.math.ec.rfc8032.Ed25519.generatePublicKey(seed, 0, pk, 0);
        return pk;
    }

    /** Signs {@code msg} with a 32-byte seed (tests and tools). */
    public static byte[] sign(byte[] seed, byte[] msg) {
        byte[] sig = new byte[SIGNATURE_SIZE];
        org.bouncycastle.math.ec.rfc8032.Ed25519.sign(seed, 0, msg, 0, msg.length, sig, 0);
        return sig;
    }

    /** First 16 hex characters of SHA-256 of the raw 32-byte public key. */
    public static String keyId(byte[] publicKey) {
        try {
            byte[] d = MessageDigest.getInstance("SHA-256").digest(publicKey);
            StringBuilder b = new StringBuilder(16);
            for (int i = 0; i < 8; i++) b.append(String.format(Locale.ROOT, "%02x", d[i] & 0xff));
            return b.toString();
        } catch (NoSuchAlgorithmException e) { throw new IllegalStateException(e); }
    }

    /** Decodes a key or signature: base64 (standard or URL-safe, padded or not) or hex; null if neither. */
    public static byte[] decode(String s) {
        if (s == null) return null;
        String v = s.trim();
        if (v.length() % 2 == 0 && v.matches("[0-9a-fA-F]+") && (v.length() == 64 || v.length() == 128)) {
            byte[] out = new byte[v.length() / 2];
            for (int i = 0; i < out.length; i++) out[i] = (byte) Integer.parseInt(v.substring(2 * i, 2 * i + 2), 16);
            return out;
        }
        try { return Base64.getDecoder().decode(v); } catch (IllegalArgumentException ignored) {}
        try { return Base64.getUrlDecoder().decode(v); } catch (IllegalArgumentException ignored) {}
        return null;
    }
}
