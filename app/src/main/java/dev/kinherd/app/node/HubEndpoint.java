// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.node;

import java.net.URI;
import java.util.Locale;
import java.util.regex.Pattern;

/**
 * Node mode, {@code "transport": "websocket"} (the default): the hub this node dials out to. {@link #url} is the full
 * {@code wss://} URL of the hub's node endpoint (a bare {@code wss://host} or {@code https://host} gets
 * {@value #PATH}); {@link #token} is the node token the hub issued; {@link #certSha256} optionally pins the hub's leaf
 * certificate (self-hosted hubs), otherwise the system trust store and host-name verification apply (a public
 * certificate, e.g. behind Cloudflare).
 */
public final class HubEndpoint {
    public static final String PATH = "/v1/nodes/connect";
    private static final Pattern HEX64 = Pattern.compile("[0-9a-f]{64}");

    public final String url, token, certSha256, host;

    private HubEndpoint(String url, String token, String certSha256, String host) {
        this.url = url; this.token = token; this.certSha256 = certSha256; this.host = host;
    }

    /** Validates one {@code "hub"} block; the exception message names the bad field (never echoes the token). */
    public static HubEndpoint of(String url, String token, String certSha256) {
        URI u;
        try { u = new URI(url == null ? "" : url.trim()); } catch (Exception e) { throw new IllegalArgumentException("url: not a URL"); }
        String scheme = u.getScheme() == null ? "" : u.getScheme().toLowerCase(Locale.ROOT);
        if (!scheme.equals("wss") && !scheme.equals("https") || u.getHost() == null)
            throw new IllegalArgumentException("url: must be wss://<host>[:port][/path] or https://<host>[:port] (TLS is required)");
        if (u.getRawQuery() != null || u.getRawFragment() != null || u.getRawUserInfo() != null)
            throw new IllegalArgumentException("url: must not have a query, fragment or user info");
        String path = u.getRawPath() == null || u.getRawPath().isEmpty() || "/".equals(u.getRawPath()) ? PATH : u.getRawPath();
        if (token == null || token.length() < 32) throw new IllegalArgumentException("token: at least 32 characters");
        for (int i = 0; i < token.length(); i++) {
            char c = token.charAt(i);
            if (c <= 0x20 || c >= 0x7f) throw new IllegalArgumentException("token: whitespace or control characters");
        }
        String fp = null;
        if (certSha256 != null && !certSha256.trim().isEmpty()) {
            fp = certSha256.replace(":", "").trim().toLowerCase(Locale.ROOT);
            if (!HEX64.matcher(fp).matches()) throw new IllegalArgumentException("certSha256: 64 hex digits (colons allowed)");
        }
        String host = u.getHost();
        String h = host.indexOf(':') >= 0 && !host.startsWith("[") ? "[" + host + "]" : host;
        return new HubEndpoint("wss://" + h + (u.getPort() > 0 ? ":" + u.getPort() : "") + path, token, fp, host);
    }

    /** The hub's HTTPS origin for REST calls (packages, recipes): {@code wss://host:port/…} → {@code https://host:port}. */
    public String httpBase() {
        String rest = url.substring("wss://".length());
        int slash = rest.indexOf('/');
        return "https://" + (slash < 0 ? rest : rest.substring(0, slash));
    }

    /** A copy with another token (the paired token from the vault). */
    public HubEndpoint withToken(String t) { return of(url, t, certSha256); }

    @Override public String toString() { return url; } // never the token
}
