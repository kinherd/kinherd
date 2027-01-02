// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import java.util.Locale;

/**
 * Turns the gateway's technical error strings into a small set of problem kinds, each with a plain-words message
 * and a suggested fix in strings.xml. The raw text stays available as "details" for support.
 */
public final class Problems {
    private Problems() {}

    /** Hub-link problems ({@code HubLink.Status.lastError}). */
    public enum Link { NONE, NO_NETWORK, TOKEN_REJECTED, HUB_REFUSED, UNREACHABLE, TIMEOUT, TLS, REPLACED, PROTOCOL, OTHER }

    /** Pairing outcomes worth explaining. */
    public enum Pairing { NONE, CODE_REJECTED, RATE_LIMITED, UNREACHABLE, DENIED, DEVICE_LIMIT, EXPIRED, OTHER_HUB, HUB_ADDRESS, INVALID_HUB, EXAMPLE_HUB, INVALID_CODE, CANCELLED, DECLINED, OTHER }

    /** Why an action failed, never null: null means that it worked. */
    public static String reason(Exception e) { return e.getMessage() == null ? e.toString() : e.getMessage(); }

    public static Link link(String raw) {
        if (raw == null || raw.trim().isEmpty()) return Link.NONE;
        String s = raw.toLowerCase(Locale.ROOT);
        if (s.contains("rejected the node token") || s.contains("http 401") || s.contains("http 403") || s.contains("4401")) return Link.TOKEN_REJECTED;
        if (s.contains("4409") || s.contains("replaced")) return Link.REPLACED;
        if (s.contains("no network")) return Link.NO_NETWORK;
        if (s.contains("certificate") || s.contains("ssl") || s.contains("tls") || s.contains("pinned")) return Link.TLS;
        if (s.contains("timeout") || s.contains("timed out") || s.contains("no welcome")) return Link.TIMEOUT;
        if (s.contains("unable to resolve") || s.contains("unknownhost") || s.contains("no address") || s.contains("refused")
                && !s.contains("hub refused") || s.contains("unreachable") || s.contains("cannot connect") || s.contains("failed to connect")
                || s.contains("connection reset") || s.contains("eof")) return Link.UNREACHABLE;
        if (s.contains("hub refused")) return Link.HUB_REFUSED;
        if (s.contains("bad message")) return Link.PROTOCOL;
        return Link.OTHER;
    }

    public static Pairing pairing(String raw) {
        if (raw == null || raw.trim().isEmpty()) return Pairing.NONE;
        String s = raw.toLowerCase(Locale.ROOT);
        if (s.contains("cancelled")) return Pairing.CANCELLED;
        if (s.contains("declined")) return Pairing.DECLINED;
        if (s.contains("device_limit") || s.contains("device limit")) return Pairing.DEVICE_LIMIT;
        if (s.contains("denied")) return Pairing.DENIED;
        if (s.contains("code is unknown") || s.contains("used or expired")) return Pairing.CODE_REJECTED;
        if (s.contains("expired")) return Pairing.EXPIRED;
        if (s.contains("too many attempts") || s.contains("http 429")) return Pairing.RATE_LIMITED;
        if (s.contains("is paired with") || s.contains("pinned the hub")) return Pairing.OTHER_HUB;
        if (s.contains("points the node at")) return Pairing.HUB_ADDRESS;
        if (s.contains("cannot reach")) return Pairing.UNREACHABLE;
        if (s.contains("hub:") && s.contains("example address")) return Pairing.EXAMPLE_HUB;
        if (s.contains("hub:") && (s.contains("url") || s.contains("https") || s.contains("address"))) return Pairing.INVALID_HUB;
        if (s.contains("code:") || s.contains("pairing code is not json") || s.contains("keyid")) return Pairing.INVALID_CODE;
        return Pairing.OTHER;
    }
}
