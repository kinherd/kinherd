// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.pair;

import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.function.Consumer;
import java.util.regex.Pattern;

/**
 * A hub found on the local network over mDNS / DNS-SD ({@code _aigw._tcp}, docs/NODE_PROTOCOL.md "LAN-first"). The
 * announcement is unauthenticated: it only says where a hub claims to be. Pairing with it goes to the hub's LAN
 * listener over TLS pinned to the announced certificate ({@link #pairUrl}, {@link #certSha256}), and only after the
 * user compared the full {@link #fingerprint} with the hub's dashboard; the pairing code or the admin's approval
 * still decides. The TXT {@code pub} URL is shown, never paired with.
 */
public final class DiscoveredHub {
    public static final String SERVICE_TYPE = "_aigw._tcp";
    static final int MAX_NAME = 63;
    private static final Pattern HEX64 = Pattern.compile("[0-9a-f]{64}");

    public final String name, certSha256, publicUrl, version;
    public final int port;
    /** Private (RFC 1918 / ULA) addresses, as literals. */
    public final List<String> addrs;

    private DiscoveredHub(String name, String certSha256, String publicUrl, String version, int port, List<String> addrs) {
        this.name = name; this.certSha256 = certSha256; this.publicUrl = publicUrl; this.version = version; this.port = port;
        this.addrs = Collections.unmodifiableList(addrs);
    }

    /** Finds hubs for at most {@code timeoutMs}; calls {@code done} once, on any thread. */
    public interface Browser { void browse(long timeoutMs, Consumer<List<DiscoveredHub>> done); }

    /**
     * Validates one resolved announcement: TXT {@code v=1}, a 64-hex {@code fp}, a port, at least one private
     * address, a safe name ({@link #safeName}); an http(s) {@code pub} when present. Null for anything else.
     */
    public static DiscoveredHub parse(String instance, int port, List<String> addrs, Map<String, String> txt) {
        if (txt == null || !"1".equals(txt.get("v")) || port < 1 || port > 65535) return null;
        String fp = txt.get("fp") == null ? "" : txt.get("fp").toLowerCase(Locale.ROOT);
        if (!HEX64.matcher(fp).matches()) return null;
        String name = txt.get("name");
        if (name == null || name.isEmpty()) name = instance;
        String ver = txt.get("ver") == null ? "" : txt.get("ver");
        if (!safeName(name) || !safeName(instance) || !safeName(ver)) return null;
        String pub = txt.get("pub") == null ? "" : txt.get("pub");
        if (!pub.isEmpty()) {
            if (pub.length() > 255 || !(pub.startsWith("https://") || pub.startsWith("http://")) || pub.contains("@")) return null;
            for (int i = 0; i < pub.length(); i++) if (pub.charAt(i) <= 0x20 || pub.charAt(i) >= 0x7f) return null;
        }
        List<String> ok = new ArrayList<>();
        if (addrs != null) for (String a : addrs) {
            String n = privateLiteral(a);
            if (n != null && !ok.contains(n)) ok.add(n);
        }
        if (ok.isEmpty()) return null;
        return new DiscoveredHub(name, fp, pub.replaceAll("/+$", ""), ver, port, ok);
    }

    /**
     * Whether a name from an announcement may be shown: at most 63 UTF-8 bytes, no control characters (C0, DEL,
     * C1) and no bidirectional formatting characters that could reorder what the confirmation shows.
     */
    public static boolean safeName(String s) {
        if (s == null || s.getBytes(StandardCharsets.UTF_8).length > MAX_NAME) return false;
        for (int i = 0; i < s.length(); ) {
            int c = s.codePointAt(i);
            if (c < 0x20 || c == 0x7f || (c >= 0x80 && c <= 0x9f) || c == 0x061c || c == 0x200e || c == 0x200f
                    || (c >= 0x202a && c <= 0x202e) || (c >= 0x2066 && c <= 0x2069) || c == 0xfffd) return false;
            i += Character.charCount(c);
        }
        return true;
    }

    /** The literal if {@code a} is an IPv4 RFC 1918 or IPv6 ULA (fc00::/7) address literal, else null. */
    static String privateLiteral(String a) {
        if (a == null) return null;
        a = a.trim();
        int pct = a.indexOf('%');
        if (pct >= 0) return null; // scoped (link-local): no use in a URL
        if (a.matches("\\d{1,3}(\\.\\d{1,3}){3}")) {
            String[] p = a.split("\\.");
            int[] o = new int[4];
            for (int i = 0; i < 4; i++) { o[i] = Integer.parseInt(p[i]); if (o[i] > 255) return null; }
            boolean priv = o[0] == 10 || (o[0] == 172 && o[1] >= 16 && o[1] <= 31) || (o[0] == 192 && o[1] == 168);
            return priv ? o[0] + "." + o[1] + "." + o[2] + "." + o[3] : null;
        }
        if (a.contains(":") && a.matches("[0-9A-Fa-f:]+")) {
            String first = a.split(":", -1)[0];
            if (first.isEmpty() || first.length() > 4) return null;
            int v = Integer.parseInt(first, 16);
            return first.length() == 4 && (v & 0xfe00) == 0xfc00 ? a.toLowerCase(Locale.ROOT) : null;
        }
        return null;
    }

    private static String host(String a) { return a.contains(":") ? "[" + a + "]" : a; }

    /** Where to pair: the hub's LAN listener on the first address (TLS, pinned to {@link #certSha256}). */
    public String pairUrl() { return "https://" + host(addrs.get(0)) + ":" + port; }

    /** The hub's LAN node endpoints ({@code wss://addr:port/v1/nodes/connect}), all pinned to {@link #certSha256}. */
    public List<String> lanUrls() {
        List<String> out = new ArrayList<>();
        for (String a : addrs) out.add("wss://" + host(a) + ":" + port + "/v1/nodes/connect");
        return out;
    }

    /** The full fingerprint people compare: all 64 hex digits, upper case, in 16 groups of four (as the dashboard). */
    public static String fingerprint(String sha) {
        String s = sha == null ? "" : sha.replace(":", "").replace("-", "").toUpperCase(Locale.ROOT);
        if (s.length() != 64) return s;
        StringBuilder b = new StringBuilder();
        for (int i = 0; i < 64; i += 4) b.append(i == 0 ? "" : "-").append(s, i, i + 4);
        return b.toString();
    }

    public String fingerprint() { return fingerprint(certSha256); }

    @Override public String toString() { return fingerprint() + " at " + String.join(", ", addrs) + " name \"" + name + "\""; }
}
