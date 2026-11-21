// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.trust;

import java.util.Base64;
import java.util.LinkedHashMap;
import java.util.Map;

/** A fixed publisher key for tests, and signing of documents the way the hub does. */
public final class TestKeys {
    public static final byte[] SEED = new byte[32], OTHER_SEED = new byte[32];
    static {
        for (int i = 0; i < 32; i++) { SEED[i] = (byte) (i + 1); OTHER_SEED[i] = (byte) (100 + i); }
    }
    public static final byte[] PUBLIC = Ed25519.publicKey(SEED), OTHER_PUBLIC = Ed25519.publicKey(OTHER_SEED);

    private TestKeys() {}

    public static TrustedPublishers trusted() { return TrustedPublishers.of(PUBLIC); }

    /** gateway.conf "trustedPublishers" entry. */
    public static String configEntry() {
        return "{\"keyId\":\"" + Ed25519.keyId(PUBLIC) + "\",\"publicKey\":\"" + Base64.getEncoder().encodeToString(PUBLIC) + "\"}";
    }

    /** Signs {@code doc} (adds "signature") with {@code seed}; returns the canonical JSON of the signed document. */
    public static String sign(Map<String, Object> doc, byte[] seed) {
        Map<String, Object> d = new LinkedHashMap<>(doc);
        d.remove("signature");
        byte[] sig = Ed25519.sign(seed, CanonicalJson.signedBytes(d));
        Map<String, Object> s = new LinkedHashMap<>();
        s.put("keyId", Ed25519.keyId(Ed25519.publicKey(seed)));
        s.put("sig", Base64.getEncoder().encodeToString(sig));
        d.put("signature", s);
        return CanonicalJson.write(d);
    }

    public static String sign(String json) throws Exception { return sign(CanonicalJson.parseObject(json), SEED); }
}
