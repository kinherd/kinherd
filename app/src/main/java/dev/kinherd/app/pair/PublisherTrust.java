// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.pair;

import dev.kinherd.app.trust.Ed25519;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.util.ArrayList;
import java.util.List;
import java.util.Locale;

/**
 * Which publisher keys a node takes from its hub at pairing. The hub is not trusted to name its own publishers: a
 * key it offers ({@code {"keyId","publicKey"}}) is accepted only when its computed keyId is in the pairing
 * payload's out-of-band {@code "publishers"} list (carried by the QR code, the CLI or the provisioning file).
 * Other offered keys are returned separately so a device with a screen can ask the user to confirm each by its
 * full fingerprint; a headless device ignores them.
 */
public final class PublisherTrust {
    /** Keys accepted (out-of-band match), keys left for on-screen confirmation, and out-of-band ids the hub did not offer. */
    public final JSONArray accepted, unconfirmed;
    public final List<String> missing;

    private PublisherTrust(JSONArray accepted, JSONArray unconfirmed, List<String> missing) {
        this.accepted = accepted; this.unconfirmed = unconfirmed; this.missing = missing;
    }

    /** True when every out-of-band keyId was matched by a key from the hub (and there was at least one). */
    public boolean verifiedOutOfBand() { return accepted.length() > 0 && missing.isEmpty(); }

    public static PublisherTrust select(JSONArray offered, List<String> outOfBandKeyIds) {
        JSONArray ok = new JSONArray(), other = new JSONArray();
        List<String> want = new ArrayList<>();
        for (String k : outOfBandKeyIds) want.add(k.toLowerCase(Locale.ROOT));
        List<String> found = new ArrayList<>();
        if (offered != null) for (int i = 0; i < offered.length(); i++) {
            JSONObject o = offered.optJSONObject(i);
            byte[] pk = o == null ? null : Ed25519.decode(o.optString("publicKey", null));
            if (pk == null || pk.length != Ed25519.PUBLIC_KEY_SIZE) continue; // malformed: ignored
            String id = Ed25519.keyId(pk);
            JSONObject entry;
            try { entry = new JSONObject().put("keyId", id).put("publicKey", java.util.Base64.getEncoder().encodeToString(pk)); }
            catch (JSONException e) { throw new IllegalStateException(e); }
            if (want.contains(id)) { if (!found.contains(id)) { ok.put(entry); found.add(id); } }
            else other.put(entry);
        }
        List<String> missing = new ArrayList<>(want);
        missing.removeAll(found);
        return new PublisherTrust(ok, other, missing);
    }

    /** Full SHA-256 fingerprint of a base64 public key, grouped for reading aloud, e.g. "3f2a 91c0 …". */
    public static String fingerprint(String publicKeyB64) {
        byte[] pk = Ed25519.decode(publicKeyB64);
        if (pk == null) return "?";
        String hex = dev.kinherd.app.model.Hashing.sha256Hex(pk);
        StringBuilder b = new StringBuilder();
        for (int i = 0; i < hex.length(); i += 4) b.append(i == 0 ? "" : " ").append(hex, i, i + 4);
        return b.toString();
    }
}
