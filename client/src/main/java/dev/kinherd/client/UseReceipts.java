// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.client;

import java.nio.charset.StandardCharsets;
import java.util.Base64;

import org.bouncycastle.math.ec.rfc8032.Ed25519;

/**
 * Use receipts of priced direct tickets (docs/DIRECT.md §5): for every call with a ticket whose route candidate
 * carried {@code "receiptKey"}, the client sends
 * {@code X-Use-Receipt: <seq>.<base64url-nopad(Ed25519-sign(receiptKey, UTF-8(jti "." seq "." sha256hex(body))))>},
 * seq = 1, 2, … per ticket. The receipt key (a per-ticket seed the hub generated) lives only in memory with the
 * cached ticket and is never logged or persisted. Signing is BouncyCastle's RFC 8032 Ed25519 (API 30 has no platform
 * Ed25519), from the {@code :bc-ed25519} subset module.
 */
final class UseReceipts {
    private UseReceipts() {}

    static final String HEADER = "X-Use-Receipt";

    /** Signs receipts for one ticket. */
    static final class Signer {
        private final byte[] seed, publicKey;
        private final String jti;

        Signer(byte[] seed, String jti) {
            if (seed == null || seed.length != Ed25519.SECRET_KEY_SIZE) throw new IllegalArgumentException("Ed25519 seed must be 32 bytes");
            this.seed = seed.clone();
            this.publicKey = UseReceipts.publicKey(this.seed);
            this.jti = jti;
        }

        byte[] publicKey() { return publicKey.clone(); }

        String receipt(int seq, byte[] body) {
            byte[] msg = (jti + "." + seq + "." + DirectHttps.sha256(body)).getBytes(StandardCharsets.UTF_8);
            return seq + "." + Base64.getUrlEncoder().withoutPadding().encodeToString(UseReceipts.sign(seed, msg));
        }

        @Override public String toString() { return "receipt signer for " + jti; } // never the key
    }

    /** Encoded Ed25519 public key of a 32-byte seed. */
    static byte[] publicKey(byte[] seed) {
        byte[] pk = new byte[Ed25519.PUBLIC_KEY_SIZE];
        Ed25519.generatePublicKey(seed, 0, pk, 0);
        return pk;
    }

    /** 64-byte Ed25519 signature (RFC 8032, pure) of {@code msg} with a 32-byte seed. */
    static byte[] sign(byte[] seed, byte[] msg) {
        byte[] sig = new byte[Ed25519.SIGNATURE_SIZE];
        Ed25519.sign(seed, 0, msg, 0, msg.length, sig, 0);
        return sig;
    }

    /** The {@code jti} of a compact ticket (its payload is base64url JSON), or null. */
    static String jti(String ticket) {
        int dot = ticket == null ? -1 : ticket.indexOf('.');
        if (dot <= 0) return null;
        try {
            String json = new String(Base64.getUrlDecoder().decode(ticket.substring(0, dot)), StandardCharsets.UTF_8);
            String j = new org.json.JSONObject(json).optString("jti", "");
            return j.isEmpty() ? null : j;
        } catch (RuntimeException | org.json.JSONException e) {
            return null;
        }
    }
}
