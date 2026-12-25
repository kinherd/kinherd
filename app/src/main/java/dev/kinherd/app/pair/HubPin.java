// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.pair;

import org.json.JSONException;
import org.json.JSONObject;

import java.net.URI;
import java.util.Locale;

/**
 * The hub a node is paired with. Once paired, the node refuses to be re-pointed (by the pair intent, a
 * provisioning file, a new QR code, or an edited gateway.conf) to any other hub until the pairing is reset
 * locally ("Reset pairing" in the app, or a {@code pairing-reset} file plus an app restart). The pin holds the
 * origin the pairing code was redeemed at, the origin of the WebSocket the token is sent to (they may differ, e.g.
 * a LAN address and the public name of the same hub) and, when the hub link pins one, its certificate.
 */
public final class HubPin {
    /** Origins such as {@code https://hub.example.com} or {@code https://10.0.0.2:8095}. */
    public final String pairOrigin, linkOrigin;
    /** SHA-256 of the hub's leaf certificate when the link pins it, else null. */
    public final String certSha256;
    /**
     * A stored pin that cannot be read (not JSON, or without its origins): the node is paired with some hub, but
     * which one is lost, so it allows no hub at all until the pairing is reset locally (as the Linux node, which
     * refuses to start pairing when its credentials do not load).
     */
    public final boolean unreadable;

    public HubPin(String pairOrigin, String linkOrigin, String certSha256) {
        this(pairOrigin, linkOrigin, certSha256, false);
    }

    private HubPin(String pairOrigin, String linkOrigin, String certSha256, boolean unreadable) {
        this.pairOrigin = origin(pairOrigin); this.linkOrigin = origin(linkOrigin); this.certSha256 = certSha256;
        this.unreadable = unreadable;
    }

    private static final String UNREADABLE = "this node's stored hub pin cannot be read, so it will not pair with or link to any hub "
            + "until the pairing is reset on the device (Reset pairing, or a pairing-reset file and an app restart)";

    /** Thrown when a pairing or config would move the node to another hub. */
    public static final class RepointException extends Exception {
        public RepointException(String msg) { super(msg); }
    }

    /** {@code https://host[:port]} of an https / wss / ws URL (scheme normalised to https, default port dropped). */
    public static String origin(String url) {
        if (url == null || url.trim().isEmpty()) return null;
        try {
            URI u = new URI(url.trim());
            if (u.getHost() == null) return null;
            int port = u.getPort();
            return "https://" + u.getHost().toLowerCase(Locale.ROOT) + (port > 0 && port != 443 ? ":" + port : "");
        } catch (Exception e) {
            return null;
        }
    }

    /** Whether {@code hubUrl} (a pairing payload's hub, or a link URL) is this pinned hub. */
    public boolean allows(String hubUrl) {
        String o = origin(hubUrl);
        return o != null && (o.equals(pairOrigin) || o.equals(linkOrigin));
    }

    /** Refuses pairing with {@code hubUrl} while pinned to another hub ({@code pinJson} null = not paired: anything goes). */
    public static void checkRepoint(String pinJson, String hubUrl) throws RepointException { checkRepoint(pinJson, hubUrl, null); }

    /**
     * As {@link #checkRepoint(String, String)}, and when the pin holds a certificate a re-pairing must present the
     * same {@code hubCertSha256}: a pin is never downgraded to system trust or swapped for another certificate
     * without a local reset.
     */
    public static void checkRepoint(String pinJson, String hubUrl, String hubCertSha256) throws RepointException {
        HubPin p = fromJson(pinJson);
        if (p == null) return;
        if (p.unreadable) throw new RepointException(UNREADABLE);
        if (!p.allows(hubUrl))
            throw new RepointException("this node is paired with " + p.pairOrigin + "; it will not switch to " + origin(hubUrl)
                    + " until the pairing is reset on the device (Reset pairing, or a pairing-reset file and an app restart)");
        if (p.certSha256 != null && !p.certSha256.equals(hubCertSha256))
            throw new RepointException("this node pinned the hub's certificate " + p.certSha256.substring(0, 12) + "…; a new pairing must carry the same "
                    + "hubCertSha256 (got " + (hubCertSha256 == null ? "none" : hubCertSha256.substring(0, Math.min(12, hubCertSha256.length())) + "…")
                    + "), or reset the pairing first");
    }

    /**
     * Checks the hub's pairing answer before anything is saved: the {@code wsUrl} it sends the node to must have the
     * origin (scheme, host, port) of the pinned link when re-pairing, else of the hub the code was redeemed at; a
     * pairing answer cannot redirect the node (and its token) to another host.
     */
    public static void checkAnswer(String pinJson, String payloadHub, String wsUrl) throws RepointException {
        HubPin p = fromJson(pinJson);
        if (p != null && p.unreadable) throw new RepointException(UNREADABLE);
        String want = p != null ? p.linkOrigin : origin(payloadHub), got = origin(wsUrl);
        if (got == null || !got.equals(want))
            throw new RepointException("the hub's answer points the node at " + got + ", not at " + want + "; refused");
    }

    /**
     * Checks the answer of a pairing redeemed at a discovered hub's LAN listener over TLS pinned to the certificate
     * the user confirmed: being authenticated by that pin, it may name another origin (the hub's public URL), but
     * only as {@code wss://} (verified against the system trust store), never a clear-text link.
     */
    public static void checkDiscoveredAnswer(String wsUrl) throws RepointException {
        if (wsUrl == null || !wsUrl.startsWith("wss://") || origin(wsUrl) == null)
            throw new RepointException("the hub's answer asks for a link that is not wss:// (" + wsUrl + "); refused");
    }

    /** The certificate to pin for pairing traffic: the pinned one if any (never weaker), else the payload's. */
    public static String certFor(String pinJson, String payloadCert) {
        HubPin p = fromJson(pinJson);
        return p != null && p.certSha256 != null ? p.certSha256 : payloadCert;
    }

    /**
     * The pin to store once the hub answered a pairing ({@code wsUrl}), from the stored pin ({@code oldPin}, null = not
     * paired) and the payload's hub and certificate. Re-pairing keeps the pinned link origin ({@link #checkAnswer})
     * and the pinned certificate ({@link #certFor}). A first pairing at a discovered hub's LAN listener may name the
     * public {@code wss://} URL ({@link #checkDiscoveredAnswer}); that link then uses system trust. The caller ran
     * {@link #checkRepoint} before contacting the hub.
     */
    public static String pinAfter(String oldPin, String payloadHub, String payloadCert, boolean discovered, String wsUrl) throws RepointException {
        String cert = certFor(oldPin, payloadCert);
        if (discovered && oldPin == null) {
            checkDiscoveredAnswer(wsUrl); // authenticated by the pinned LAN connection: may name the public wss:// URL
            if (!java.util.Objects.equals(origin(wsUrl), origin(payloadHub))) cert = null; // the public link: system trust
        } else checkAnswer(oldPin, payloadHub, wsUrl);
        return new HubPin(payloadHub, wsUrl, cert).toJson();
    }

    /** Refuses a hub link (from gateway.conf) that is not the pinned hub, so the token never goes elsewhere. */
    public static void checkLink(String pinJson, String linkUrl, String certSha256) throws RepointException {
        HubPin p = fromJson(pinJson);
        if (p == null) return;
        if (p.unreadable) throw new RepointException(UNREADABLE);
        String o = origin(linkUrl);
        if (o == null || !o.equals(p.linkOrigin))
            throw new RepointException("hub.url " + o + " is not the paired hub " + p.linkOrigin + " (reset the pairing to change hubs)");
        if (p.certSha256 != null && !p.certSha256.equals(certSha256))
            throw new RepointException("hub.certSha256 differs from the certificate pinned at pairing (reset the pairing to change it)");
    }

    public String toJson() {
        try {
            JSONObject o = new JSONObject().put("pair", pairOrigin).put("link", linkOrigin);
            if (certSha256 != null) o.put("certSha256", certSha256);
            return o.toString();
        } catch (JSONException e) { throw new IllegalStateException(e); }
    }

    /**
     * The stored pin: null when there is none (not paired), and an {@link #unreadable} pin, which allows no hub,
     * when the stored text does not parse or lacks either origin. A damaged pin never reads as "not paired".
     */
    public static HubPin fromJson(String s) {
        if (s == null || s.isEmpty()) return null;
        try {
            JSONObject o = new JSONObject(s);
            String c = o.optString("certSha256", "");
            HubPin p = new HubPin(o.optString("pair", null), o.optString("link", null), c.isEmpty() ? null : c);
            return p.pairOrigin == null || p.linkOrigin == null ? new HubPin(null, null, null, true) : p;
        } catch (JSONException e) {
            return new HubPin(null, null, null, true);
        }
    }

    static int ciProbe() { return 1; }
}
