// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.peer;

import dev.kinherd.app.sched.Clock;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.io.IOException;
import java.util.ArrayList;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

/**
 * The hub's model nodes and what each offers. Two sources: statically configured nodes ({@code "nodes"} / legacy
 * {@code "peers"}), polled as below, and nodes that register themselves ({@link #register}) with a heartbeat every
 * {@link NodeRegistrar#INTERVAL_MS}; a registered node is dropped {@link #NODE_TTL_MS} after its last heartbeat.
 * Configured nodes come first in routing order, then registered ones in registration order.
 *
 * <p>Configured nodes: what each offers from polling its {@code GET /v1/models} (every {@link #POLL_INTERVAL_MS} and on
 * demand). Polls carry {@code X-Gateway-Hop: 1}, so a peer answers with its own installed models only and never
 * re-exports ours (no routing loops through listings). A listing counts while its last poll succeeded and is younger
 * than {@link #STALE_MS}; a failed poll or forward drops it until the next successful poll. Thread-safe: network I/O
 * happens outside the lock.
 */
public final class PeerDirectory {
    public static final long POLL_INTERVAL_MS = 60_000, STALE_MS = 3 * POLL_INTERVAL_MS, ON_DEMAND_MIN_MS = 10_000;
    public static final int POLL_TIMEOUT_MS = 5_000;
    public static final String HOP_HEADER = "X-Gateway-Hop";
    /** A registered node without a heartbeat for this long is forgotten. */
    public static final long NODE_TTL_MS = 90_000;
    /** At most this many registered nodes (registration is authenticated, but keep the table bounded). */
    public static final int MAX_REGISTERED = 32;

    /** Point-in-time state of one peer. */
    public static final class State {
        public final Peer peer;
        /** Models the peer has installed (its JSON objects), empty when unreachable. */
        public final List<JSONObject> models;
        public final long lastOkMs, lastPollMs;
        public final String error;
        /** True for a self-registered node (then {@link #info} holds what it reported and lastOkMs is its last heartbeat). */
        public final boolean registered;
        /** Registered nodes: {"label","version","capacity"} as reported; null for configured nodes. */
        public final JSONObject info;

        State(Peer peer, List<JSONObject> models, long lastOkMs, long lastPollMs, String error) {
            this(peer, models, lastOkMs, lastPollMs, error, false, null);
        }

        State(Peer peer, List<JSONObject> models, long lastOkMs, long lastPollMs, String error, boolean registered, JSONObject info) {
            this.peer = peer; this.models = models; this.lastOkMs = lastOkMs; this.lastPollMs = lastPollMs; this.error = error;
            this.registered = registered; this.info = info;
        }

        State with(List<JSONObject> m, long lastPoll, String err) { return new State(peer, m, lastOkMs, lastPoll, err, registered, info); }
    }

    private final List<Peer> peers;
    private final PeerTransport transport;
    private final Clock clock;
    private final Map<String, State> states = new LinkedHashMap<>(); // guarded by this
    private long lastOnDemand = Long.MIN_VALUE / 2;                  // guarded by this

    public PeerDirectory(List<Peer> peers, PeerTransport transport, Clock clock) {
        this.peers = Collections.unmodifiableList(new ArrayList<>(peers));
        this.transport = transport;
        this.clock = clock;
        for (Peer p : this.peers) states.put(p.name, new State(p, Collections.emptyList(), 0, 0, "not polled yet"));
    }

    public List<Peer> peers() { return peers; }

    /** True when no node is configured statically (registered nodes may still appear). */
    public boolean isEmpty() { return peers.isEmpty(); }

    /**
     * Adds or refreshes a self-registered node (a heartbeat). {@code p.name} comes from the hub's node token, so a
     * node can only (re)register itself. Returns null on success, else why it was refused.
     */
    public synchronized String register(Peer p, List<JSONObject> models, JSONObject info) {
        prune();
        State old = states.get(p.name);
        if (old != null && !old.registered) return "node \"" + p.name + "\" is configured statically on this hub";
        if (old == null && registeredCount() >= MAX_REGISTERED) return "too many registered nodes (" + MAX_REGISTERED + ")";
        long now = clock.nowMs();
        states.put(p.name, new State(p, Collections.unmodifiableList(new ArrayList<>(models)), now, now, null, true, info));
        return null;
    }

    /** Removes registered nodes whose last heartbeat is older than {@link #NODE_TTL_MS}. Returns how many. */
    public synchronized int prune() {
        long now = clock.nowMs();
        int n = 0;
        for (java.util.Iterator<State> it = states.values().iterator(); it.hasNext(); ) {
            State s = it.next();
            if (s.registered && now - s.lastOkMs > NODE_TTL_MS) { it.remove(); n++; }
        }
        return n;
    }

    private int registeredCount() {
        int n = 0;
        for (State s : states.values()) if (s.registered) n++;
        return n;
    }

    private boolean fresh(State s, long now) {
        return s.error == null && now - s.lastOkMs <= (s.registered ? NODE_TTL_MS : STALE_MS);
    }

    /** Polls every peer once (sequentially). */
    public void pollAll() {
        synchronized (this) { lastOnDemand = clock.nowMs(); }
        for (Peer p : peers) poll(p);
    }

    /** Polls all peers unless any poll started in the last {@link #ON_DEMAND_MIN_MS}. Returns true if it polled. */
    public boolean refreshIfDue() {
        synchronized (this) {
            long now = clock.nowMs();
            if (now - lastOnDemand < ON_DEMAND_MIN_MS) return false;
            lastOnDemand = now;
        }
        for (Peer p : peers) poll(p);
        return true;
    }

    void poll(Peer p) {
        long now = clock.nowMs();
        List<JSONObject> models = new ArrayList<>();
        String err = null;
        try {
            Map<String, String> h = new LinkedHashMap<>();
            h.put(HOP_HEADER, "1");
            h.put("Accept", "application/json");
            PeerTransport.Response r = transport.send(p, "GET", "/v1/models", h, null, POLL_TIMEOUT_MS);
            if (r.status != 200) {
                err = "HTTP " + r.status + errorCode(r.body);
            } else {
                JSONArray a = new JSONObject(r.body).getJSONArray("models");
                for (int i = 0; i < a.length(); i++) {
                    JSONObject m = a.optJSONObject(i);
                    if (m == null || m.optString("id").isEmpty()) continue;
                    String loc = m.optString("location", "local"); // gateways before peer routing send no location
                    if ("local".equals(loc)) models.add(m);
                }
            }
        } catch (IOException e) {
            err = e.getMessage() == null ? e.getClass().getSimpleName() : e.getMessage();
        } catch (JSONException | RuntimeException e) {
            err = "bad /v1/models answer: " + e.getMessage();
        }
        synchronized (this) {
            State old = states.get(p.name);
            states.put(p.name, err == null
                    ? new State(p, Collections.unmodifiableList(models), now, now, null)
                    : new State(p, Collections.emptyList(), old == null ? 0 : old.lastOkMs, now, err));
        }
    }

    /** First peer (config order) with a fresh listing that includes {@code modelId}, or null. */
    public synchronized Peer find(String modelId) {
        prune();
        long now = clock.nowMs();
        for (State s : states.values()) {
            if (!fresh(s, now)) continue;
            for (JSONObject m : s.models) if (modelId.equals(m.optString("id"))) return s.peer;
        }
        return null;
    }

    /** The peer's JSON for {@code modelId} (as polled), or null. */
    public synchronized JSONObject model(Peer p, String modelId) {
        State s = states.get(p.name);
        if (s == null) return null;
        for (JSONObject m : s.models) if (modelId.equals(m.optString("id"))) return m;
        return null;
    }

    /** Every fresh remote model, first peer wins for duplicate ids, in config order: id → peer. */
    public synchronized Map<String, Peer> remoteModels() {
        prune();
        long now = clock.nowMs();
        Map<String, Peer> out = new LinkedHashMap<>();
        for (State s : states.values()) {
            if (!fresh(s, now)) continue;
            for (JSONObject m : s.models) out.putIfAbsent(m.optString("id"), s.peer);
        }
        return out;
    }

    /** A forward to {@code p} failed at the transport level: stop routing to it until the next successful poll. */
    public synchronized void markFailed(Peer p, String error) {
        State s = states.get(p.name);
        if (s != null) states.put(p.name, s.with(Collections.emptyList(), clock.nowMs(), error));
    }

    /** The peer said it no longer has {@code modelId}: drop it from that peer's listing. */
    public synchronized void forgetModel(Peer p, String modelId) {
        State s = states.get(p.name);
        if (s == null) return;
        List<JSONObject> left = new ArrayList<>();
        for (JSONObject m : s.models) if (!modelId.equals(m.optString("id"))) left.add(m);
        states.put(p.name, s.with(Collections.unmodifiableList(left), s.lastPollMs, s.error));
    }

    public synchronized List<State> snapshot() { prune(); return new ArrayList<>(states.values()); }

    /** True if the peer's last poll succeeded and is fresh. */
    public synchronized boolean reachable(Peer p) {
        State s = states.get(p.name);
        return s != null && fresh(s, clock.nowMs());
    }

    private static String errorCode(String body) {
        try {
            JSONObject e = new JSONObject(body).optJSONObject("error");
            return e == null ? "" : " " + e.optString("code");
        } catch (Exception x) {
            return "";
        }
    }
}
