// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.peer;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.util.ArrayList;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;

/**
 * Gateways seen on the LAN via mDNS ({@code _aigateway._tcp}) that are <em>not</em> configured as peers. Purely
 * informational: they are shown on the status screen and in {@code GET /v1/peers} so the owner can add them, and are
 * never routed to (trust comes only from a {@code "peers"} entry with a pinned certSha256). This gateway itself and
 * configured peers (same certificate, or same host and port) are left out. Thread-safe.
 */
public final class DiscoveredGateways {
    /** One advertised gateway. TXT values are untrusted and length-limited. */
    public static final class Gateway {
        public final String name, host, version, certSha256;
        public final int port;
        /** {@link #HUB} ({@code _aigateway._tcp}) or {@link #NODE} ({@code _aigateway-node._tcp}). */
        public final String kind;

        Gateway(String name, String host, int port, String version, String certSha256, String kind) {
            this.name = name; this.host = host; this.port = port; this.version = version; this.certSha256 = certSha256; this.kind = kind;
        }
    }

    public static final String HUB = "hub", NODE = "node";

    private final java.util.function.Supplier<List<Peer>> configured;
    private final Map<String, Gateway> found = new LinkedHashMap<>(); // service name → gateway, guarded by this
    private volatile String selfCert;

    public DiscoveredGateways(List<Peer> configured) {
        List<Peer> copy = new ArrayList<>(configured);
        this.configured = () -> copy;
    }

    /** {@code known} is asked on every update and listing, so nodes that registered meanwhile drop out of the list. */
    public DiscoveredGateways(java.util.function.Supplier<List<Peer>> known) { this.configured = known; }

    private boolean isKnown(String host, int port, String cert) {
        for (Peer p : configured.get())
            if (p.certSha256.equals(cert) || p.host.equalsIgnoreCase(host == null ? "" : host) && p.port == port) return true;
        return false;
    }

    /** This gateway's own certificate SHA-256, so its own advertisement is ignored. */
    public void setSelfCert(String sha256) { selfCert = norm(sha256); }

    public synchronized void found(String serviceName, String host, int port, String name, String version, String certSha256) {
        found(HUB, serviceName, host, port, name, version, certSha256);
    }

    /** {@code kind} is {@link #HUB} or {@link #NODE}; entries are keyed by kind and service name. */
    public synchronized void found(String kind, String serviceName, String host, int port, String name, String version, String certSha256) {
        String cert = norm(certSha256);
        if (cert != null && cert.equals(selfCert)) return;
        if (isKnown(host, port, cert)) return;
        String key = kind + "/" + clip(serviceName);
        if (found.size() >= 32 && !found.containsKey(key)) return; // bounded: TXT records are untrusted input
        found.put(key, new Gateway(clip(name == null ? serviceName : name), clip(host), port, clip(version), cert, kind));
    }

    public synchronized void lost(String serviceName) { lost(HUB, serviceName); }

    public synchronized void lost(String kind, String serviceName) { found.remove(kind + "/" + clip(serviceName)); }

    public synchronized void clear() { found.clear(); }

    public synchronized List<Gateway> list() {
        List<Gateway> out = new ArrayList<>();
        for (Gateway g : found.values()) if (!isKnown(g.host, g.port, g.certSha256)) out.add(g);
        return Collections.unmodifiableList(out);
    }

    public synchronized JSONArray json() {
        JSONArray a = new JSONArray();
        try {
            for (Gateway g : list())
                a.put(new JSONObject().put("name", g.name).put("kind", g.kind).put("host", g.host).put("port", g.port)
                        .put("version", g.version == null ? JSONObject.NULL : g.version)
                        .put("certSha256", g.certSha256 == null ? JSONObject.NULL : g.certSha256).put("configured", false));
        } catch (JSONException e) {
            throw new IllegalStateException(e);
        }
        return a;
    }

    private static String norm(String sha) {
        if (sha == null) return null;
        String s = sha.replace(":", "").trim().toLowerCase(Locale.ROOT);
        return s.matches("[0-9a-f]{64}") ? s : null;
    }

    private static String clip(String s) { return s == null ? null : s.length() <= 64 ? s : s.substring(0, 64); }
}
