// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.peer;

import dev.kinherd.app.sched.Clock;
import dev.kinherd.app.security.CallbackToken;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.io.IOException;
import java.util.LinkedHashMap;
import java.util.Map;
import java.util.function.Supplier;

/**
 * Node mode: registers this node with its hub ({@code POST /v1/nodes/register}) at start and every
 * {@link #INTERVAL_MS}, over HTTPS pinned to the hub's certificate and with the node token the hub issued. The hub
 * routes to the advertised URL and pins the advertised certificate; it calls back with {@link CallbackToken}, which
 * is sent only here. Nothing is sent until the HTTPS server is listening ({@link #setSelf}). Thread-safe.
 */
public final class NodeRegistrar {
    public static final long INTERVAL_MS = 30_000;
    public static final int TIMEOUT_MS = 5_000;
    public static final String PATH = "/v1/nodes/register";

    private final Peer hub;
    private final PeerTransport transport;
    private final Clock clock;
    private final String name, appVersion;
    private final CallbackToken callback;
    private final Supplier<JSONArray> models;
    private final Supplier<JSONObject> capacity;

    private String selfUrl, selfCert;      // guarded by this
    private String hubName, nodeName;      // guarded by this, from the hub's last answer
    private String error = "not registered yet";
    private long lastOkMs;

    /**
     * @param models   this node's installed models (the objects of its own {@code GET /v1/models})
     * @param capacity e.g. {"memoryBudgetMB","memoryUsedMB","queueSize"}
     */
    public NodeRegistrar(Peer hub, PeerTransport transport, Clock clock, String name, String appVersion, CallbackToken callback,
                         Supplier<JSONArray> models, Supplier<JSONObject> capacity) {
        this.hub = hub; this.transport = transport; this.clock = clock; this.name = name; this.appVersion = appVersion;
        this.callback = callback; this.models = models; this.capacity = capacity;
    }

    /** Where this node is listening ({@code https://ip:port}) and its certificate's SHA-256; null while not listening. */
    public synchronized void setSelf(String url, String certSha256) { selfUrl = url; selfCert = certSha256; }

    public Peer hub() { return hub; }

    private volatile dev.kinherd.app.security.HubLease lease;

    /** Local tokens' lease (docs/REVOCATION.md): renewed by every accepted registration, ended by a 401/403. */
    public void lease(dev.kinherd.app.security.HubLease l) { lease = l; }

    private volatile java.util.function.BiConsumer<Integer, String> revocations;

    /** After each accepted registration, the GET /v1/revocations status and body go to {@code c} (docs/REVOCATION.md). */
    public void revocations(java.util.function.BiConsumer<Integer, String> c) { revocations = c; }

    /** Registers once now. Returns true on success. Never throws. */
    public boolean register() {
        String url, cert;
        synchronized (this) {
            url = selfUrl; cert = selfCert;
            if (url == null || cert == null) { error = "not listening yet"; return false; }
        }
        String err = null, hn = null, nn = null;
        try {
            JSONObject body = new JSONObject().put("name", name).put("url", url).put("certSha256", cert)
                    .put("callbackToken", callback.value()).put("models", models.get()).put("capacity", capacity.get())
                    .put("version", appVersion);
            Map<String, String> h = new LinkedHashMap<>();
            h.put("Content-Type", "application/json");
            h.put("Accept", "application/json");
            PeerTransport.Response r = transport.send(hub, "POST", PATH, h, body.toString().getBytes(java.nio.charset.StandardCharsets.UTF_8), TIMEOUT_MS);
            JSONObject o = r.body == null ? null : new JSONObject(r.body);
            dev.kinherd.app.security.HubLease l = lease;
            if (l != null && r.status == 401) l.revoke(); // the node key is refused
            if (r.status == 200 && o != null) {
                if (l != null) l.confirm(clock.nowMs());
                hn = o.optString("hub", null);
                nn = o.optString("node", null);
            } else {
                JSONObject e = o == null ? null : o.optJSONObject("error");
                err = "hub answered " + r.status + (e == null ? "" : " " + e.optString("code") + ": " + e.optString("message"));
            }
        } catch (IOException e) {
            err = "hub unreachable: " + (e.getMessage() == null ? e.getClass().getSimpleName() : e.getMessage());
        } catch (JSONException | RuntimeException e) {
            err = "bad answer from hub: " + e.getMessage();
        }
        synchronized (this) {
            error = err;
            if (err == null) { lastOkMs = clock.nowMs(); hubName = hn; nodeName = nn; }
        }
        java.util.function.BiConsumer<Integer, String> rc = revocations;
        if (err == null && rc != null) {
            try {
                Map<String, String> h = new LinkedHashMap<>();
                h.put("Accept", "application/json");
                PeerTransport.Response r = transport.send(hub, "GET", "/v1/revocations", h, null, TIMEOUT_MS);
                rc.accept(r.status, r.status == 200 ? r.body : null);
            } catch (IOException | RuntimeException ignored) {} // offline: the max age decides
        }
        return err == null;
    }

    /** For the status screen: "Node of pixel-7-pro (https://…), registered as tv 12 s ago" or the last error. */
    public synchronized String status() {
        String of = "Node of " + (hubName == null ? hub.url : hubName + " (" + hub.url + ")");
        if (error == null) return of + ", registered as " + nodeName + " " + (clock.nowMs() - lastOkMs) / 1000 + " s ago";
        return of + ": " + error + (lastOkMs == 0 ? "" : " (last registered " + (clock.nowMs() - lastOkMs) / 1000 + " s ago)");
    }

    public synchronized String hubName() { return hubName; }
}
