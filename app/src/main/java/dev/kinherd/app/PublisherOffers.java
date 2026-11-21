// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import android.content.Context;

import dev.kinherd.app.pair.HubPin;
import dev.kinherd.app.pair.OfferedPublisherKeys;
import dev.kinherd.app.trust.TrustedPublishers;

import org.json.JSONArray;
import org.json.JSONObject;

import java.io.File;
import java.util.ArrayList;
import java.util.List;

/**
 * The process-wide {@link OfferedPublisherKeys} store, in app-private internal storage ({@code filesDir}, not the
 * adb-writable external files dir), loaded once and bound to the hub the vault pin names.
 */
final class PublisherOffers {
    private static OfferedPublisherKeys store;

    private PublisherOffers() {}

    static synchronized OfferedPublisherKeys store(Context ctx) {
        Context app = ctx.getApplicationContext();
        if (store == null) store = OfferedPublisherKeys.load(new File(app.getFilesDir(), OfferedPublisherKeys.FILE), pairedHub(app));
        return store;
    }

    /** The store if already loaded (status reads never touch the disk), else null. */
    static synchronized OfferedPublisherKeys loaded() { return store; }

    /** The pairing origin of the pinned hub, or null when not paired. */
    static String pairedHub(Context ctx) {
        HubPin p = HubPin.fromJson(CoreHolder.vault(ctx).pin());
        return p == null ? null : p.pairOrigin;
    }

    /** keyIds of {@code trustedPublishers} in gateway.conf (malformed or missing: none). */
    static List<String> trusted(Context ctx) {
        try {
            String t = NodePairing.readConf(ctx.getApplicationContext());
            JSONArray a = t.isEmpty() ? null : new JSONObject(t).optJSONArray("trustedPublishers");
            return a == null ? new ArrayList<>() : TrustedPublishers.parse(a).keyIds();
        } catch (Exception e) {
            return new ArrayList<>();
        }
    }
}
