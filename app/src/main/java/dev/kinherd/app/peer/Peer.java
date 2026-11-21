// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.peer;

import java.net.URI;
import java.util.Locale;
import java.util.regex.Pattern;

/**
 * Another gateway this one may forward to (gateway.conf {@code "peers"}): its name, base URL, the token this gateway
 * presents to it, and the SHA-256 of its certificate (DER), which is the only thing trusted for it.
 */
public final class Peer {
    public static final Pattern NAME = Pattern.compile("[A-Za-z0-9._-]{1,64}");
    private static final Pattern HEX64 = Pattern.compile("[0-9a-f]{64}");

    public final String name, url, token, certSha256;
    /** Host and port from {@link #url}. */
    public final String host;
    public final int port;

    private Peer(String name, String url, String token, String certSha256, String host, int port) {
        this.name = name; this.url = url; this.token = token; this.certSha256 = certSha256; this.host = host; this.port = port;
    }

    /** Validates and normalises one peer entry; the message of the exception names the bad field. */
    public static Peer of(String name, String url, String token, String certSha256) {
        if (name == null || !NAME.matcher(name).matches()) throw new IllegalArgumentException("name: must match " + NAME.pattern());
        URI u;
        try { u = new URI(url == null ? "" : url.trim()); } catch (Exception e) { throw new IllegalArgumentException("url: not a URL"); }
        if (!"https".equalsIgnoreCase(u.getScheme()) || u.getHost() == null || u.getPort() < 1)
            throw new IllegalArgumentException("url: must be https://<host>:<port>");
        if (u.getRawPath() != null && !u.getRawPath().isEmpty() && !"/".equals(u.getRawPath()) || u.getRawQuery() != null)
            throw new IllegalArgumentException("url: must not have a path or query");
        if (token == null || token.length() < 32) throw new IllegalArgumentException("token: at least 32 characters");
        for (int i = 0; i < token.length(); i++) {
            char c = token.charAt(i);
            if (c <= 0x20 || c >= 0x7f) throw new IllegalArgumentException("token: whitespace or control characters");
        }
        String fp = certSha256 == null ? "" : certSha256.replace(":", "").trim().toLowerCase(Locale.ROOT);
        if (!HEX64.matcher(fp).matches()) throw new IllegalArgumentException("certSha256: 64 hex digits (colons allowed)");
        String host = u.getHost();
        return new Peer(name, "https://" + (host.indexOf(':') >= 0 && !host.startsWith("[") ? "[" + host + "]" : host) + ":" + u.getPort(),
                token, fp, host, u.getPort());
    }

    @Override public String toString() { return name + " (" + url + ")"; } // never the token
}
