// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.trust;

import org.json.JSONArray;
import org.json.JSONObject;

import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.ArrayList;

/**
 * The publisher keys this node trusts for recipes and model packages (gateway.conf
 * {@code "trustedPublishers": [{"keyId": "<16 hex>", "publicKey": "<base64 of 32 bytes>"}]}). A signed document
 * carries {@code "signature": {"keyId", "sig"}}; {@code sig} is the base64 Ed25519 signature of the canonical JSON of
 * the document without {@code "signature"} ({@link CanonicalJson#signedBytes}). Immutable.
 */
public final class TrustedPublishers {
    public static final TrustedPublishers NONE = new TrustedPublishers(Collections.emptyMap());

    private final Map<String, byte[]> keys; // keyId (lowercase) → raw public key

    private TrustedPublishers(Map<String, byte[]> keys) { this.keys = keys; }

    /** Why a document was refused. */
    public static final class SignatureException extends Exception {
        public SignatureException(String msg) { super(msg); }
    }

    /**
     * Parses the config list. Each entry's {@code keyId} must equal the key's own id (a typo would otherwise
     * silently trust nothing); {@code keyId} may be omitted and is then computed.
     *
     * @throws IllegalArgumentException with a message naming the bad entry
     */
    public static TrustedPublishers parse(JSONArray a) {
        if (a == null || a.length() == 0) return NONE;
        Map<String, byte[]> m = new LinkedHashMap<>();
        for (int i = 0; i < a.length(); i++) {
            JSONObject o = a.optJSONObject(i);
            String at = "trustedPublishers[" + i + "]";
            if (o == null) throw new IllegalArgumentException(at + ": must be {\"keyId\", \"publicKey\"}");
            byte[] pk = Ed25519.decode(o.optString("publicKey", null));
            if (pk == null || pk.length != Ed25519.PUBLIC_KEY_SIZE)
                throw new IllegalArgumentException(at + ".publicKey: base64 of a 32-byte Ed25519 public key");
            String id = Ed25519.keyId(pk), given = o.optString("keyId", "").trim().toLowerCase(Locale.ROOT);
            if (!given.isEmpty() && !given.equals(id))
                throw new IllegalArgumentException(at + ".keyId: \"" + given + "\" does not match the key (its id is " + id + ")");
            m.put(id, pk);
        }
        return new TrustedPublishers(Collections.unmodifiableMap(m));
    }

    public static TrustedPublishers of(byte[]... publicKeys) {
        Map<String, byte[]> m = new LinkedHashMap<>();
        for (byte[] pk : publicKeys) m.put(Ed25519.keyId(pk), pk.clone());
        return new TrustedPublishers(Collections.unmodifiableMap(m));
    }

    public int size() { return keys.size(); }
    public boolean isEmpty() { return keys.isEmpty(); }
    public List<String> keyIds() { return new ArrayList<>(keys.keySet()); }

    /** Whether {@code doc} carries a signature object at all. */
    public static boolean isSigned(Map<String, Object> doc) { return doc.get("signature") instanceof Map; }

    /**
     * Verifies {@code doc}'s signature; returns the signer's keyId.
     *
     * @throws SignatureException unsigned, malformed signature, unknown key or a signature that does not verify
     */
    public String verify(Map<String, Object> doc) throws SignatureException {
        Object so = doc.get("signature");
        if (so == null) throw new SignatureException("not signed");
        if (!(so instanceof Map)) throw new SignatureException("signature: must be {\"keyId\", \"sig\"}");
        Map<?, ?> s = (Map<?, ?>) so;
        if (!(s.get("keyId") instanceof String) || !(s.get("sig") instanceof String))
            throw new SignatureException("signature: keyId and sig are required strings");
        String keyId = ((String) s.get("keyId")).trim().toLowerCase(Locale.ROOT);
        byte[] pk = keys.get(keyId);
        if (pk == null) throw new SignatureException("signed by untrusted key " + keyId
                + (keys.isEmpty() ? " (no trustedPublishers configured)" : " (trusted: " + String.join(", ", keys.keySet()) + ")"));
        byte[] sig = Ed25519.decode((String) s.get("sig"));
        if (sig == null || sig.length != Ed25519.SIGNATURE_SIZE) throw new SignatureException("signature: sig is not a base64 64-byte signature");
        if (!Ed25519.verify(pk, CanonicalJson.signedBytes(doc), sig))
            throw new SignatureException("signature does not verify (tampered, or signed with another key)");
        return keyId;
    }
}
