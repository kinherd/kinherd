// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.pair;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.util.Collections;

/**
 * Recovery for nodes paired before offered publisher keys were persisted (node-v0.2.3 and earlier): a device that is
 * paired, trusts no publisher and has no offered key on record asks its hub again ({@code GET /v1/publishers}, node
 * key auth over the pinned hub link) and records the answer as {@code pending} offers. Those still go through the
 * on-screen fingerprint confirmation: nothing here trusts a key, so a hub cannot slip one in this way either.
 */
public final class PublisherRecovery {
    private PublisherRecovery() {}

    public static final String PATH = "/v1/publishers";

    /** What a recovery attempt did. */
    public enum Result {
        /** Not needed or not possible now (not paired, headless, a key trusted, offers on record, no hub link, done this start). */
        SKIPPED,
        /** The hub could not be reached: not counted, tried again at the next start. */
        OFFLINE,
        /**
         * The hub has not approved this device yet ({@code node_pending}): not counted, asked again as soon as the
         * hub link reports the approval (a hosted account approves after the pairing, so the first ask comes too early).
         */
        PENDING_APPROVAL,
        /** The hub answered with an error status or a body that is not a publisher list. */
        REFUSED,
        /** The hub trusts no publisher key. */
        NONE_OFFERED,
        /** Keys recorded as pending offers and queued for confirmation. */
        OFFERED
    }

    /**
     * Whether to ask the hub: paired, with a screen to ask on, linked to the hub, no trusted publisher, nothing on
     * record (pending or ignored), and not yet tried since this start ({@code force}: the person asked in Settings).
     */
    public static boolean shouldFetch(boolean paired, boolean headless, boolean linked, int trustedCount, int offersOnRecord,
                                      boolean triedThisStart, boolean force) {
        return paired && !headless && linked && trustedCount == 0 && offersOnRecord == 0 && (force || !triedThisStart);
    }

    /** Whether an answer to {@code GET /v1/publishers} means "not approved yet" (403 {@code node_pending}). */
    public static boolean pendingApproval(int status, String body) {
        if (status != 403 || body == null) return false;
        try {
            JSONObject e = new JSONObject(body).optJSONObject("error");
            return e != null && "node_pending".equals(e.optString("code"));
        } catch (JSONException x) {
            return false;
        }
    }

    /**
     * The keys from a {@code {"publishers":[{keyId, publicKey, …}]}} answer, validated like pairing offers: malformed
     * keys are dropped and each keyId is recomputed from its public key ({@link PublisherTrust#select}). With no
     * out-of-band keyIds, every key comes back unconfirmed: none is accepted here.
     *
     * @throws IllegalArgumentException when the body is not such an object
     */
    public static JSONArray parse(String body) {
        JSONArray a;
        try { a = new JSONObject(body == null ? "" : body).getJSONArray("publishers"); }
        catch (JSONException e) { throw new IllegalArgumentException("not a publisher list: " + e.getMessage()); }
        PublisherTrust pt = PublisherTrust.select(a, Collections.emptyList());
        if (pt.accepted.length() != 0) throw new IllegalStateException("recovered keys are never accepted without confirmation");
        // the hub may list a key twice: one prompt per keyId
        JSONArray out = new JSONArray();
        java.util.Set<String> seen = new java.util.HashSet<>();
        for (int i = 0; i < pt.unconfirmed.length(); i++) {
            JSONObject k = pt.unconfirmed.optJSONObject(i);
            if (k != null && seen.add(k.optString("keyId"))) out.put(k);
        }
        return out;
    }
}
