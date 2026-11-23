// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.pair;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.net.URI;
import java.util.ArrayList;
import java.util.List;
import java.util.Locale;
import java.util.regex.Pattern;

/**
 * What a pairing QR code, the {@code pair} intent extra, a {@code pairing-request.json} provisioning file or manual
 * entry carries: {@code {"v":1,"hub":"https://hub.example.com","code":"ABCD2345"}}. The code is a short one-time
 * code the hub issued; it is upper-cased, and spaces and dashes are dropped so "abcd-2345" typed on a TV remote
 * works. Without a code the node uses the hub's device authorization flow ({@link DeviceFlow}). The extras
 * {@code trustedPublishers}, {@code autoApplyRecipes} and {@code headless} are parsed here but honoured only when
 * the payload came from a provisioning file (whoever can write that file already controls the device). Any source
 * may carry {@code "publishers": ["<keyId>"]} and {@code "hubCertSha256"} (see the fields).
 */
public final class PairingPayload {
    private static final Pattern CODE = Pattern.compile("[A-Z0-9]{4,32}"), KEY_ID = Pattern.compile("[0-9a-f]{16}"),
            HEX64 = Pattern.compile("[0-9a-f]{64}");

    public final String hub;
    /** The one-time code, or null for the device authorization flow. */
    public final String code;
    /**
     * Out-of-band publisher keyIds ({@code "publishers": ["<keyId>"]}): the node trusts a publisher key the hub
     * offers only when its keyId is in this list (the QR code / CLI carries it, so a hub cannot add keys on its own).
     */
    public final List<String> publishers;
    /** SHA-256 of the hub's leaf certificate ({@code "hubCertSha256"}): pinned for pairing and the hub link. */
    public final String hubCertSha256;
    /** Provisioning-file extras (null when absent). */
    public final JSONArray trustedPublishers;
    public final Boolean autoApplyRecipes, headless;

    /**
     * True for a hub found over mDNS ({@link DiscoveredHub}): {@link #hub} is its LAN listener and {@link #hubCertSha256}
     * the certificate the user confirmed; the pairing answer (authenticated by that pin) may then send the node to
     * the hub's public wss:// URL ({@link HubPin#checkDiscoveredAnswer}).
     */
    public final boolean discovered;

    private PairingPayload(String hub, String code, List<String> publishers, String hubCertSha256, JSONArray trustedPublishers,
                           Boolean autoApplyRecipes, Boolean headless) {
        this(hub, code, publishers, hubCertSha256, trustedPublishers, autoApplyRecipes, headless, false);
    }

    private PairingPayload(String hub, String code, List<String> publishers, String hubCertSha256, JSONArray trustedPublishers,
                           Boolean autoApplyRecipes, Boolean headless, boolean discovered) {
        this.discovered = discovered;
        this.hub = hub; this.code = code; this.publishers = publishers == null ? List.of() : List.copyOf(publishers);
        this.hubCertSha256 = hubCertSha256; this.trustedPublishers = trustedPublishers; this.autoApplyRecipes = autoApplyRecipes; this.headless = headless;
    }

    public boolean deviceFlow() { return code == null; }

    public static PairingPayload parse(String json) {
        JSONObject o;
        try { o = new JSONObject(json == null ? "" : json.trim()); }
        catch (JSONException e) { throw new IllegalArgumentException("pairing code is not JSON {\"v\":1,\"hub\",\"code\"}"); }
        if (o.optInt("v", 1) != 1) throw new IllegalArgumentException("pairing payload version " + o.opt("v") + " is not supported (update the app)");
        String code = o.optString("code", "").trim();
        PairingPayload p = code.isEmpty() ? of(o.optString("hub", ""), null, true) : of(o.optString("hub", ""), code, false);
        Object tp = o.opt("trustedPublishers");
        if (tp != null && !(tp instanceof JSONArray)) throw new IllegalArgumentException("trustedPublishers: must be a list");
        List<String> pubs = new ArrayList<>();
        Object pa = o.opt("publishers");
        if (pa instanceof String) pa = new JSONArray().put(pa);
        if (pa != null && !(pa instanceof JSONArray)) throw new IllegalArgumentException("publishers: must be a list of keyIds");
        if (pa != null) for (int i = 0; i < ((JSONArray) pa).length(); i++) {
            String k = ((JSONArray) pa).optString(i, "").trim().toLowerCase(Locale.ROOT);
            if (!KEY_ID.matcher(k).matches()) throw new IllegalArgumentException("publishers[" + i + "]: a keyId is 16 hex characters");
            pubs.add(k);
        }
        String cert = o.optString("hubCertSha256", "").replace(":", "").trim().toLowerCase(Locale.ROOT);
        if (!cert.isEmpty() && !HEX64.matcher(cert).matches()) throw new IllegalArgumentException("hubCertSha256: 64 hex characters");
        return new PairingPayload(p.hub, p.code, pubs, cert.isEmpty() ? null : cert, (JSONArray) tp,
                o.has("autoApplyRecipes") ? o.optBoolean("autoApplyRecipes") : null, o.has("headless") ? o.optBoolean("headless") : null);
    }

    /** From manual entry; {@code hub} may omit the scheme ("hub.example.com"). A code is required. */
    public static PairingPayload of(String hub, String code) { return of(hub, code, false); }

    private static PairingPayload of(String hub, String code, boolean deviceFlow) {
        String h = hub == null ? "" : hub.trim();
        if (!h.isEmpty() && !h.contains("://")) h = "https://" + h;
        URI u;
        try { u = new URI(h); } catch (Exception e) { throw new IllegalArgumentException("hub: not a URL"); }
        if (!"https".equalsIgnoreCase(u.getScheme()) || u.getHost() == null)
            throw new IllegalArgumentException("hub: must be an https:// URL");
        if (u.getRawQuery() != null || u.getRawFragment() != null || u.getRawUserInfo() != null)
            throw new IllegalArgumentException("hub: must not have a query, fragment or user info");
        String path = u.getRawPath() == null ? "" : u.getRawPath().replaceAll("/+$", "");
        String base = "https://" + u.getHost().toLowerCase(Locale.ROOT) + (u.getPort() > 0 ? ":" + u.getPort() : "") + path;
        if (deviceFlow) return new PairingPayload(base, null, null, null, null, null, null);
        String c = code == null ? "" : code.replaceAll("[\\s-]", "").toUpperCase(Locale.ROOT);
        if (!CODE.matcher(c).matches()) throw new IllegalArgumentException("code: 4–32 letters or digits");
        return new PairingPayload(base, c, null, null, null, null, null);
    }

    /**
     * Pairing with a hub the user picked from mDNS discovery after comparing its full fingerprint: at its LAN listener,
     * pinned to that certificate. {@code code} null or empty = device authorization.
     */
    public static PairingPayload discovered(DiscoveredHub h, String code) {
        String c = code == null ? "" : code.replaceAll("[\\s-]", "").toUpperCase(Locale.ROOT);
        if (!c.isEmpty() && !CODE.matcher(c).matches()) throw new IllegalArgumentException("code: 4–32 letters or digits");
        return new PairingPayload(h.pairUrl(), c.isEmpty() ? null : c, null, h.certSha256, null, null, null, true);
    }

    /** Device authorization flow (no code) against {@code hub}. */
    public static PairingPayload deviceFlow(String hub) { return of(hub, null, true); }

    /**
     * A hub address typed by hand (code entry or "Show me a code"): refuses an empty field and the documentation's
     * example hosts before anything is contacted, so a placeholder never turns into a DNS timeout.
     */
    public static void requireTypedHub(String hub) {
        String h = hub == null ? "" : hub.trim();
        if (h.isEmpty()) throw new IllegalArgumentException("hub: enter the hub's address (an https URL)");
        String host = h.replaceFirst("^[A-Za-z][A-Za-z0-9+.-]*://", "").replaceFirst("[:/].*$", "").toLowerCase(Locale.ROOT);
        if (host.equals("example") || host.endsWith(".example") || host.matches("(.+\\.)?example\\.(com|org|net)"))
            throw new IllegalArgumentException("hub: " + host + " is an example address, not a hub");
    }

    /** Accepts a whole payload (JSON), a code with a separately typed hub, or an empty code (device flow). */
    public static PairingPayload fromInput(String hub, String codeOrJson) {
        String v = codeOrJson == null ? "" : codeOrJson.trim();
        if (v.startsWith("{")) return parse(v);
        return v.isEmpty() ? deviceFlow(hub) : of(hub, v);
    }

    @Override public String toString() { return hub + (code == null ? " (device authorization)" : " (code " + code.charAt(0) + "…)"); }
}
