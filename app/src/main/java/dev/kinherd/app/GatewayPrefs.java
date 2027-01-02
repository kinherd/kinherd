// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import android.content.Context;
import android.content.SharedPreferences;

/**
 * Remembers whether the owner left the gateway running, so it is restarted after a reboot only in that case, and whether
 * the model question of a new pairing still waits for an answer ({@link dev.kinherd.app.ui.ModelOffer}).
 */
final class GatewayPrefs {
    private static final String FILE = "gateway", ENABLED = "enabled", OFFER_MODEL = "offerModel";

    private GatewayPrefs() {}

    static boolean enabled(Context c) { return prefs(c).getBoolean(ENABLED, false); }

    static void setEnabled(Context c, boolean on) { prefs(c).edit().putBoolean(ENABLED, on).apply(); }

    static boolean offerModel(Context c) { return prefs(c).getBoolean(OFFER_MODEL, false); }

    static void setOfferModel(Context c, boolean on) { prefs(c).edit().putBoolean(OFFER_MODEL, on).apply(); }

    private static SharedPreferences prefs(Context c) { return c.getSharedPreferences(FILE, Context.MODE_PRIVATE); }
}
