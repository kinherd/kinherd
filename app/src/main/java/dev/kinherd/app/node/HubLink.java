// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.node;

import dev.kinherd.app.sched.Clock;
import dev.kinherd.app.sched.RunStats;

import org.json.JSONArray;
import org.json.JSONObject;

import java.util.List;
import java.util.concurrent.Executor;
import java.util.concurrent.RejectedExecutionException;

/**
 * Node mode over WebSocket: keeps one outbound connection to the hub ({@link HubEndpoint}), says hello, sends
 * heartbeats every {@code heartbeatSec} the hub asked for, runs the hub's jobs and answers each with a result
 * (docs/NODE_PROTOCOL.md). The node needs no inbound port, so it works behind NAT and on mobile data.
 *
 * <ul>
 *   <li><b>Reconnect:</b> after a failure or close, {@link Backoff} (1 s → 60 s, jittered); the attempt counter resets
 *       once the hub's {@code welcome} arrives. A token the hub's public URL rejects (HTTP 401/403) retries at the slowest
 *       rate; a LAN endpoint that refuses (a proxy in front of it may) only leads to the next candidate.</li>
 *   <li><b>Network:</b> {@link #network} pauses on "no network" and reconnects at once (backoff reset) when the
 *       default network comes back or changes, since a socket on the old network would only time out.</li>
 *   <li><b>Jobs:</b> up to {@code maxInFlight} at a time on {@code jobs}; beyond that, or when the executor refuses,
 *       the hub gets a 429 {@code busy} result at once. The scheduler's own limits (a model's queue full → 429, load
 *       failure → 503) arrive as the job's result.</li>
 *   <li><b>Benchmarks:</b> checked after each heartbeat and on the hub's request ({@link BenchmarkTracker}).</li>
 *   <li><b>LAN-first:</b> the hub's LAN endpoints (from its welcome, saved by the backend and restored with
 *       {@link #setLan}) are dialled before the public URL; a dial that fails before the welcome moves to the next
 *       candidate at once, and only when every candidate failed does the link back off. While on the public URL it
 *       asks {@link Connector#probe} every {@value #FAILBACK_MS} ms (doubling after each round without an answer, and
 *       after a switch that did not end in a LAN welcome, up to {@value #FAILBACK_MAX_MS} ms) whether a LAN endpoint answers again (no token
 *       is sent) and, when no job runs, switches back. LAN endpoints are {@code wss://} only and pinned to the
 *       certificate the welcome named, so a LAN never sees the token in clear and a foreign network with the same
 *       address cannot take it.</li>
 * </ul>
 *
 * Thread-safety: all state is guarded by {@code this}; socket events from stale sockets are ignored.
 */
public final class HubLink {
    /** Time allowed from starting a connection to the hub's welcome. */
    public static final long HANDSHAKE_MS = 20_000;
    /** The same for a LAN endpoint: it answers fast or not at all. */
    public static final long LAN_HANDSHAKE_MS = 5_000;
    /** How often a link on the public URL checks whether a LAN endpoint is back. */
    public static final long FAILBACK_MS = 120_000;
    /**
     * After every round in which no LAN endpoint answered, the next check waits twice as long, up to this (a LAN
     * endpoint that cannot be reached from this network, e.g. across VLANs without a firewall rule, is otherwise
     * probed every two minutes forever). The same after a switch that ended on the public URL again: an endpoint whose
     * health check answers but whose WebSocket does not must not cost the public link every two minutes. A new LAN list
     * or a LAN welcome starts again at {@link #FAILBACK_MS}.
     */
    public static final long FAILBACK_MAX_MS = 30 * 60_000;
    /** How long {@link #rehelloWhenIdle} waits for running jobs. */
    public static final long REHELLO_MAX_MS = 10 * 60_000;
    /** At most one LAN discovery (mDNS) per this interval, and how long one may take. */
    public static final long DISCOVER_EVERY_MS = 60_000, DISCOVER_TIMEOUT_MS = 5_000;

    /**
     * Finds the hub's LAN endpoints on the local network (mDNS {@code _aigw._tcp}); calls {@code done} once, on any
     * thread. Asked only when every remembered LAN endpoint failed (the list is stale); only answers pinned to a
     * certificate the hub already advertised over the authenticated link are dialled ({@link #discovered}).
     */
    public interface Discovery { void browse(java.util.function.Consumer<List<NodeProtocol.LanEndpoint>> done); }

    public enum State {
        STOPPED("stopped"), OFFLINE("no network"), CONNECTING("connecting"), CONNECTED("connected"), BACKOFF("backoff");
        public final String label;
        State(String l) { label = l; }
    }

    /** One open (or opening) WebSocket. Implementations must not block. */
    public interface Socket {
        /** Queues a text frame; false if the socket is closed or its send buffer is full. */
        boolean send(String text);
        void close(int code, String reason);
    }

    /** Socket events, delivered on any thread. */
    public interface Events {
        void opened(Socket s);
        void text(Socket s, String text);
        void closed(Socket s, int code, String reason);
        /** @param httpStatus status of a refused upgrade (e.g. 401), or 0 */
        void failed(Socket s, String error, int httpStatus);
    }

    /** Opens a WebSocket to the hub with {@code Authorization: Bearer <token>}; returns at once. */
    public interface Connector {
        Socket open(HubEndpoint hub, Events events);
        /**
         * Checks, without the token, whether {@code ep} answers (TLS against its pin, then {@code GET /healthz} = 200);
         * calls {@code done} once, on any thread. The default says no, so a connector without it never fails back.
         */
        default void probe(HubEndpoint ep, Probe done) { done.result(false); }
    }

    /** Answer of {@link Connector#probe}. */
    public interface Probe { void result(boolean reachable); }

    /** What the node offers the hub; implemented over GatewayApi / ModelScheduler. */
    public interface Backend {
        /** Runs one job (blocking) through the normal API path; returns status and JSON body. */
        Answer run(String hubName, String model, String contentType, byte[] body);
        /**
         * {@link #run(String, String, String, byte[])} with how the job reached this node ({@code "hub-lan"},
         * {@code "hub-public"}, or null when unknown), for the dashboard's recent jobs.
         */
        default Answer run(String hubName, String model, String contentType, byte[] body, String path) { return run(hubName, model, contentType, body); }
        /** The same, saying whether the job is for another owner (the run frame's {@code "otherOwner"}). */
        default Answer run(String hubName, String model, String contentType, byte[] body, String path, Boolean otherOwner) {
            return run(hubName, model, contentType, body, path);
        }
        /**
         * The same with the job's live channel ({@code job}: its chunk sink when the hub asked for a stream, and the
         * hub's cancel); only chat models use it.
         */
        default Answer run(String hubName, String model, String contentType, byte[] body, String path, Boolean otherOwner,
                           dev.kinherd.app.chat.ChatModels.Job job) {
            return run(hubName, model, contentType, body, path, otherOwner);
        }
        /**
         * Whether the hello announces {@code chat-stream} and {@code cancel}: the chat engine is on and has a model
         * loaded (docs/NODE_PROTOCOL.md "Chat models and streaming").
         */
        default boolean chatStream() { return false; }
        /**
         * The hub accepted this node (a welcome; {@code publishesRevocations}: its {@code "revocations"}) or refused
         * its key (HTTP 401/403, close 4401); {@code accepted} false then.
         */
        default void hubContact(boolean accepted, boolean publishesRevocations) {}
        /** Models for hello / heartbeat ({@link NodeProtocol#models}). */
        JSONArray models();
        /** Requests waiting in model queues. */
        int queue();
        List<RunStats> stats();
        /** The node's direct listener for hello / heartbeat ({@code "direct"}, docs/DIRECT.md), or null. */
        default JSONObject direct() { return null; }
        /** The device probe for hello ({@code "probe"}, docs/DEVICE_PROBE.md), or null. */
        default JSONObject probe() { return null; }
        /**
         * Ticket keys from a welcome (null when it had none). Called only for welcomes on the authenticated hub link,
         * which is the only place ticket keys may come from.
         */
        default void ticketKeys(java.util.Map<String, byte[]> keys) {}
        /** The owner protections for hello / heartbeat ({@code "protections"}), or null when the node has none. */
        default JSONObject protections() { return null; }
        /** The hub's LAN endpoints changed (from a welcome): save them so the next start can use them offline. */
        default void lanEndpoints(List<NodeProtocol.LanEndpoint> eps) {}
        /** End-to-end sealing (docs/E2E.md): the node's job keys, or null when it takes no sealed jobs. */
        default dev.kinherd.app.sealing.NodeSealing sealing() { return null; }
        /** The hub approved this node: a welcome without "pending", or the approval frame (on the reader thread). */
        default void approved() {}
    }

    /** A job's HTTP-style answer. */
    public static final class Answer {
        public final int status;
        public final String json;
        /** Retry-After in seconds (429 / 503), 0 = none. */
        public final int retryAfter;
        /** Token usage for the result frame ({@code input_tokens} / {@code output_tokens}), or null. */
        public final JSONObject usage;
        public Answer(int status, String json) { this(status, json, 0); }
        public Answer(int status, String json, int retryAfter) { this(status, json, retryAfter, null); }
        public Answer(int status, String json, int retryAfter, JSONObject usage) {
            this.status = status; this.json = json; this.retryAfter = retryAfter; this.usage = usage;
        }
    }

    /** Hub close codes (docs/NODE_PROTOCOL.md) after which reconnecting quickly would not help. */
    static final int CLOSE_BAD_HELLO = 4400, CLOSE_REPLACED = 4409, CLOSE_TOO_MANY = 4429;

    /** Delayed tasks (the link's timer); tests drive a manual one. */
    public interface Timer {
        Cancellable schedule(Runnable r, long delayMs);
    }

    public interface Cancellable { void cancel(); }

    /** Called (outside the lock) whenever the state changes, e.g. to update the notification. */
    public interface Listener { void changed(HubLink link); }

    /**
     * Extra hub → node message types (recipes) and the moment a connection is welcomed (to flush queued frames).
     * Called outside the lock, on the socket's thread; implementations must not block.
     */
    public interface Extension {
        void welcomed(HubLink link);
        /** A hub frame of a type the link itself does not handle; {@code text} is the whole frame. */
        void message(HubLink link, String type, String text);
    }

    private final HubEndpoint hub;
    private final Connector connector;
    private final Backend backend;
    private final Timer timer;
    private final Executor jobs;
    /**
     * Where jobKeyFor answers are computed (a key derivation and a signature each): one daemon thread with a queue of
     * 64, further requests dropped (the hub times them out and asks again later), never the socket thread.
     */
    Executor keyWork = keyExecutor();

    static Executor keyExecutor() {
        java.util.concurrent.ThreadPoolExecutor x = new java.util.concurrent.ThreadPoolExecutor(1, 1, 30, java.util.concurrent.TimeUnit.SECONDS,
                new java.util.concurrent.ArrayBlockingQueue<>(64), r -> {
                    Thread t = new Thread(r, "aigw-buyer-keys");
                    t.setDaemon(true);
                    return t;
                }, new java.util.concurrent.ThreadPoolExecutor.DiscardPolicy());
        x.allowCoreThreadTimeOut(true);
        return x;
    }
    private final int maxInFlight;
    private final Backoff backoff;
    private final Clock clock;
    private final String name, appVersion;
    private final JSONObject device;
    private final BenchmarkTracker bench = new BenchmarkTracker();
    private volatile Listener listener;
    private volatile Extension extension;

    // guarded by this
    private boolean running, networkUp = true, welcomed, pending;
    /** {@link Extension#welcomed} has run for the current connection ({@link #ready}). */
    private boolean announced;
    /** {@link Backend#approved} ran for this link's current approval (reset when a welcome or frame says pending). */
    private boolean approvedFired;
    /** The current connection's hub routes only to serving nodes (welcome {@code routesOnServing}). */
    private boolean routesOnServing;
    /** The current connection's seller alias (welcome {@code sealAlias}), or null. */
    private String sealAlias;
    /** The current connection's hello announced {@code chat-stream} and {@code cancel}. */
    private boolean helloStreams;
    /** Jobs in flight by run id, for the hub's cancel frames. */
    private final java.util.Map<String, dev.kinherd.app.chat.ChatModels.Job> runs = new java.util.HashMap<>();
    private Object network;
    private State state = State.STOPPED;
    private Socket socket;
    private Cancellable retry, heartbeat, handshake, failback, discoverTimeout;
    private Cancellable rehello; // not null: this connection ends for a new hello once no job runs
    private int discoverGen;
    private long lastDiscoverMs = Long.MIN_VALUE / 2;
    private List<HubEndpoint> lan = new java.util.ArrayList<>();
    private List<HubEndpoint> hubLan = lan; // as the hub last named them: lan without what a discovery added
    private long failbackMs = FAILBACK_MS; // lock held: the current failback interval (doubles on failed rounds)
    private boolean failbackTried; // lock held: the public link was dropped for a LAN endpoint, no welcome since
    /** Index of the candidate being dialled or used: 0..lan.size()-1 a LAN endpoint, lan.size() the public URL. */
    private int cand;
    private HubEndpoint active;
    private int attempts, inFlight, hubLimit, heartbeatSec = NodeProtocol.DEFAULT_HEARTBEAT_SEC;
    private long retryAtMs, connectedAtMs;
    private long served, failed, rejectedBusy;
    private String hubName, nodeName, lastError;

    public HubLink(HubEndpoint hub, Connector connector, Backend backend, Timer timer, Executor jobs, int maxInFlight, Backoff backoff,
                   Clock clock, String name, String appVersion, JSONObject device) {
        this.hub = hub; this.connector = connector; this.backend = backend; this.timer = timer; this.jobs = jobs;
        this.maxInFlight = Math.max(1, maxInFlight); this.backoff = backoff; this.clock = clock; this.name = name;
        this.appVersion = appVersion; this.device = device;
    }

    public void setListener(Listener l) { listener = l; }

    public void setExtension(Extension e) { extension = e; }

    private volatile Discovery discovery;

    /** LAN discovery for a stale remembered LAN list (null: none). */
    public void setDiscovery(Discovery d) { discovery = d; }

    /**
     * The discovered endpoints a node may dial with its token: cleaned like a welcome's list (wss:// only), pinned to
     * a certificate one of the known endpoints carries, and not known already. With no known pin nothing qualifies:
     * an mDNS answer is unauthenticated and never a trust anchor by itself.
     */
    public static List<NodeProtocol.LanEndpoint> discovered(List<NodeProtocol.LanEndpoint> found, List<NodeProtocol.LanEndpoint> known) {
        java.util.Set<String> pins = new java.util.HashSet<>(), urls = new java.util.HashSet<>();
        for (NodeProtocol.LanEndpoint k : known) { if (k.certSha256 != null) pins.add(k.certSha256); urls.add(k.url); }
        JSONArray a = new JSONArray();
        if (found != null) for (NodeProtocol.LanEndpoint e : found) {
            try { a.put(new JSONObject().put("url", e.url).put("certSha256", e.certSha256)); } catch (org.json.JSONException ignored) {}
        }
        List<NodeProtocol.LanEndpoint> out = new java.util.ArrayList<>();
        for (NodeProtocol.LanEndpoint e : NodeProtocol.lan(a))
            if (e.certSha256 != null && pins.contains(e.certSha256) && !urls.contains(e.url)) out.add(e);
        return out;
    }

    /** Sends a frame on the current, welcomed connection; false when there is none (the caller may queue it). */
    public boolean send(String frame) {
        Socket s;
        synchronized (this) {
            if (socket == null || !welcomed) return false;
            s = socket;
        }
        return s.send(frame);
    }

    public HubEndpoint hub() { return hub; }

    /** The endpoint in use (or being dialled): a LAN endpoint or {@link #hub()}. */
    public synchronized HubEndpoint active() { return active == null ? hub : active; }

    /** Whether the link uses (or dials) a LAN endpoint. */
    public synchronized boolean viaLan() { return active != null && active != hub; }

    /** The LAN endpoints to dial first (e.g. restored from the last welcome); takes effect on the next dial. */
    public synchronized void setLan(List<NodeProtocol.LanEndpoint> eps) { lan = hubLan = endpoints(eps); failbackMs = FAILBACK_MS; }

    private List<HubEndpoint> endpoints(List<NodeProtocol.LanEndpoint> eps) {
        List<HubEndpoint> out = new java.util.ArrayList<>();
        if (eps == null) return out;
        for (NodeProtocol.LanEndpoint e : eps) {
            if (e.url.equals(hub.url)) continue;
            try { out.add(HubEndpoint.of(e.url, hub.token, e.certSha256)); } catch (IllegalArgumentException ignored) {}
        }
        return out;
    }

    public synchronized List<NodeProtocol.LanEndpoint> lan() {
        List<NodeProtocol.LanEndpoint> out = new java.util.ArrayList<>();
        for (HubEndpoint e : lan) out.add(new NodeProtocol.LanEndpoint(e.url, e.certSha256));
        return out;
    }

    /**
     * Connected, and the extension knows of this very welcome. {@link State#CONNECTED} alone is earlier: saving the
     * welcome's LAN addresses and keys comes between the two.
     */
    public synchronized boolean ready() { return state == State.CONNECTED && announced; }

    /** The name the hub registered this node under (from the last welcome), or null. */
    public synchronized String nodeName() { return nodeName; }

    /**
     * Sends a heartbeat now (e.g. when the direct listener's address changed), outside the regular schedule.
     * False when there is no welcomed connection.
     */
    public boolean heartbeatNow() { return send(NodeProtocol.heartbeat(reportedModels(), backend.queue(), backend.direct(), backend.protections())); }

    /**
     * The models for a hello or heartbeat. While the owner protections pause the node, only a hub that routes on
     * {@code serving} (welcome {@code routesOnServing}) gets them; an older hub gets none, or it would route jobs to
     * the paused node, which refuses them.
     */
    private JSONArray reportedModels() {
        JSONArray m = backend.models();
        boolean routes;
        synchronized (this) { routes = routesOnServing; }
        if (routes) return m;
        JSONObject p = backend.protections();
        return p != null && !p.optBoolean("serving", true) ? new JSONArray() : m;
    }

    // ---- lifecycle ----

    /** Starts connecting (or waits for a network). Idempotent. */
    public void start() {
        synchronized (this) {
            if (running) return;
            running = true;
            attempts = 0;
            cand = 0;
            if (networkUp) connect(); else state = State.OFFLINE;
        }
        fire();
    }

    /** Closes the connection and connects again at once, so the hub gets a fresh hello (e.g. a new device probe). */
    public void rehello() {
        synchronized (this) { redial(); }
        fire();
    }

    /** As {@link #rehello}, after the running jobs have sent their results, or after {@link #REHELLO_MAX_MS}. */
    public void rehelloWhenIdle() {
        synchronized (this) {
            if (inFlight == 0) redial();
            else if (socket != null && rehello == null) {
                final Socket s = socket;
                rehello = timer.schedule(() -> {
                    synchronized (this) { if (s == socket) redial(); }
                    fire();
                }, REHELLO_MAX_MS);
            }
        }
        fire();
    }

    /** Lock held. */
    private void redial() {
        if (!running || socket == null) return;
        drop(1000, "new hello");
        attempts = 0;
        cand = 0;
        if (networkUp) connect();
    }

    /** Closes the connection and stops reconnecting. */
    public void stop() {
        synchronized (this) {
            running = false;
            drop(1001, "node stopping");
            cancelRetry();
            state = State.STOPPED;
        }
        fire();
    }

    /**
     * The device's default network: null = none (pause), otherwise an identity for it (Android {@code Network}).
     * A new or returning network reconnects at once with the backoff reset.
     */
    public void network(Object net) {
        synchronized (this) {
            if (net == null) {
                if (!networkUp && network == null) return;
                networkUp = false;
                network = null;
                drop(1001, "network lost");
                cancelRetry();
                if (running) state = State.OFFLINE;
            } else {
                boolean changed = !networkUp || !net.equals(network);
                networkUp = true;
                network = net;
                if (!changed || !running) return;
                drop(1001, "network changed");
                attempts = 0;
                cand = 0;
                connect();
            }
        }
        fire();
    }

    /** Sends every available benchmark result now (also what a hub "benchmark" request does). */
    public void benchmarkNow() { sendBenchmarks(true); }

    // ---- connection ----

    /** Called with the lock held. */
    private void connect() {
        cancelRetry();
        welcomed = false;
        routesOnServing = false; // until this connection's welcome says otherwise
        state = State.CONNECTING;
        if (cand > lan.size()) cand = lan.size();
        final int gen = ++discoverGen; // a new dial makes any discovery still running stale
        if (discoverTimeout != null) { discoverTimeout.cancel(); discoverTimeout = null; }
        Discovery d = discovery;
        if (d != null && cand > 0 && cand == lan.size() && clock.nowMs() - lastDiscoverMs >= DISCOVER_EVERY_MS) {
            // every remembered LAN endpoint failed: look for the hub on the LAN before the public URL
            lastDiscoverMs = clock.nowMs();
            final List<NodeProtocol.LanEndpoint> known = lan();
            active = null;
            discoverTimeout = timer.schedule(() -> onDiscovered(gen, known, null), DISCOVER_TIMEOUT_MS);
            try { d.browse(found -> onDiscovered(gen, known, found)); }
            catch (RuntimeException e) { onDiscovered(gen, known, null); }
            return;
        }
        final boolean viaLan = cand < lan.size();
        final HubEndpoint ep = viaLan ? lan.get(cand) : hub;
        active = ep;
        Socket opened;
        try {
            opened = connector.open(ep, new Events() {
                @Override public void opened(Socket x) { onOpen(x); }
                @Override public void text(Socket x, String t) { onText(x, t); }
                @Override public void closed(Socket x, int code, String reason) { onClosed(x, code, reason); }
                @Override public void failed(Socket x, String error, int http) { onGone(x, error, http); }
            });
        } catch (RuntimeException e) {
            lastError = "cannot connect: " + e.getMessage();
            if (viaLan) { cand++; connect(); return; }
            cand = 0;
            scheduleRetry();
            return;
        }
        final Socket s = opened;
        socket = s;
        handshake = timer.schedule(() -> {
            Socket stale;
            synchronized (this) {
                if (socket != s || welcomed) return;
                stale = s;
            }
            stale.close(1002, "no welcome");
            onGone(stale, "no welcome from the hub within " + (viaLan ? LAN_HANDSHAKE_MS : HANDSHAKE_MS) / 1000 + " s", 0);
        }, viaLan ? LAN_HANDSHAKE_MS : HANDSHAKE_MS);
    }

    private void onOpen(Socket s) {
        synchronized (this) {
            if (s != socket) return;
        }
        dev.kinherd.app.sealing.NodeSealing sealing = backend.sealing();
        boolean streams = backend.chatStream();
        synchronized (this) {
            if (s != socket) return;
            helloStreams = streams;
        }
        String hello = NodeProtocol.hello(name, appVersion, reportedModels(), device, backend.direct(), backend.probe(), backend.protections());
        List<String> features = new java.util.ArrayList<>();
        if (streams) { features.add(NodeProtocol.FEATURE_CHAT_STREAM); features.add(NodeProtocol.FEATURE_CANCEL); }
        if (sealing != null) features.add(NodeProtocol.FEATURE_SEAL_ALIAS);
        if (sealing != null && sealing.buyerKeys() != null) features.add(NodeProtocol.FEATURE_PER_BUYER_KEYS);
        features.add(NodeProtocol.FEATURE_SEALED_OTHERS);
        features.add(NodeProtocol.FEATURE_REVOCATIONS);
        hello = NodeProtocol.withFeatures(hello, features.toArray(new String[0]));
        s.send(NodeProtocol.withJobKey(hello, sealing == null ? null : sealing.bundle()));
    }

    private void onText(Socket s, String text) {
        synchronized (this) { if (s != socket) return; }
        NodeProtocol.Incoming m;
        try {
            m = NodeProtocol.parse(text);
        } catch (NodeProtocol.ProtocolException e) {
            synchronized (this) { lastError = "bad message from hub: " + e.getMessage(); }
            if (e.requestId != null) s.send(NodeProtocol.error(e.requestId, 400, "bad_request", e.getMessage()));
            fire();
            return;
        }
        if (m instanceof NodeProtocol.Welcome) welcome(s, (NodeProtocol.Welcome) m);
        else if (m instanceof NodeProtocol.Run) dispatch(s, (NodeProtocol.Run) m);
        else if (m instanceof NodeProtocol.Cancel) {
            dev.kinherd.app.chat.ChatModels.Job j;
            synchronized (this) { j = s == socket && helloStreams ? runs.get(((NodeProtocol.Cancel) m).id) : null; }
            if (j != null) j.cancel(); // unknown ids are ignored; the run still sends its result
        }
        else if (m instanceof NodeProtocol.BenchmarkRequest) sendBenchmarks(true);
        else if (m instanceof NodeProtocol.TicketKeys) {
            boolean ok;
            synchronized (this) { ok = s == socket && welcomed; }
            if (ok) try { backend.ticketKeys(((NodeProtocol.TicketKeys) m).keys); } catch (RuntimeException ignored) {}
        }
        else if (m instanceof NodeProtocol.Approval) {
            boolean now = false;
            synchronized (this) {
                if (s == socket && "approved".equals(((NodeProtocol.Approval) m).status) && pending) { pending = false; now = !approvedFired; approvedFired = true; }
            }
            fire();
            if (now) try { backend.approved(); } catch (RuntimeException ignored) {}
        }
        else if (m instanceof NodeProtocol.JobKeyFor) jobKeyFor(s, (NodeProtocol.JobKeyFor) m);
        else if ("jobKeyStatus".equals(m.type) && backend.sealing() != null) {
            try {
                org.json.JSONObject o = new org.json.JSONObject(text);
                String line = backend.sealing().proofStatus(o.optString("kid", ""), o.optString("status", ""), o.optString("reason", ""));
                if (line != null) synchronized (this) { if (!line.contains("active")) lastError = line; }
            } catch (org.json.JSONException ignored) {}
            fire();
        }
        else {
            Extension x = extension; // e.g. "recipes"; anything nobody handles is ignored (forward compatibility)
            if (x != null) try { x.message(this, m.type, text); } catch (RuntimeException e) { synchronized (this) { lastError = m.type + ": " + e.getMessage(); } }
        }
    }

    /** The hub's {@code jobKeyFor}: that buyer's v2 bundle and proof for this hub (per-buyer keys; else ignored). */
    private void jobKeyFor(Socket s, NodeProtocol.JobKeyFor f) {
        dev.kinherd.app.sealing.NodeSealing sealing = backend.sealing();
        dev.kinherd.app.sealing.BuyerKeys b = sealing == null ? null : sealing.buyerKeys();
        String hub;
        synchronized (this) {
            if (s != socket || !welcomed) return;
            hub = hubName;
        }
        if (b == null) return;
        keyWork.execute(() -> {
            String a = b.answer(hub, f.buyer, f.nonce); // derives an Ed25519 key and signs
            synchronized (this) { if (s != socket) return; } // the connection changed meanwhile: the hub has forgotten it
            s.send(a);
        });
    }

    private void welcome(Socket s, NodeProtocol.Welcome w) {
        List<NodeProtocol.LanEndpoint> learned = null;
        boolean approvedNow = false;
        synchronized (this) {
            if (s != socket) return;
            welcomed = true;
            if (active != hub) failbackMs = FAILBACK_MS;
            else if (failbackTried) backOffFailback();
            failbackTried = false;
            List<HubEndpoint> eps = endpoints(w.lan); // the next dial starts over (cand = 0) with this list
            boolean news = !sameUrls(eps, hubLan);
            lan = hubLan = eps;
            if (news) {
                learned = lan();
                failbackMs = FAILBACK_MS; // a new list: check it soon
            }
            if (handshake != null) { handshake.cancel(); handshake = null; }
            hubName = w.hub;
            nodeName = w.node;
            hubLimit = w.maxInFlight;
            heartbeatSec = w.heartbeatSec;
            pending = w.pending;
            routesOnServing = w.routesOnServing;
            sealAlias = w.sealAlias;
            // approved() is for work that waited for the approval: once per approval, not on every reconnect
            if (w.pending) approvedFired = false;
            else if (!approvedFired) { approvedFired = true; approvedNow = true; }
            attempts = 0;
            lastError = null;
            connectedAtMs = clock.nowMs();
            announced = false;
            state = State.CONNECTED;
            scheduleHeartbeat();
            scheduleFailback();
        }
        if (!w.pending) try { backend.hubContact(true, w.revocations); } catch (RuntimeException ignored) {} // pending: not vouched for yet
        if (approvedNow) try { backend.approved(); } catch (RuntimeException ignored) {}
        if (w.routesOnServing && !w.pending) {
            // the hello withheld the models while paused (the hub's kind was not known yet): this hub may have them
            JSONObject p = backend.protections();
            if (p != null && !p.optBoolean("serving", true)) heartbeatNow();
        }
        if (learned != null) try { backend.lanEndpoints(learned); } catch (RuntimeException ignored) {}
        try { backend.ticketKeys(w.ticketKeys); } catch (RuntimeException ignored) {}
        dev.kinherd.app.sealing.NodeSealing sealing = backend.sealing();
        if (sealing != null && w.sealingNonce != null) { // proof of possession: sealed jobs are routed only after it
            String proof = sealing.startProof(w.hub, w.sealingNonce);
            if (proof != null) send(proof);
        }
        fire();
        bench.welcomed();
        sendBenchmarks(false);
        Extension x = extension;
        if (x != null) try { x.welcomed(this); } catch (RuntimeException ignored) {}
        synchronized (this) { if (s == socket) announced = true; } // not for a connection that replaced this one meanwhile
    }

    /** Close code of a revoked node key. */
    static final int CLOSE_REVOKED = 4401;

    private void onClosed(Socket s, int code, String reason) {
        if (code == CLOSE_REVOKED) { synchronized (this) { if (s != socket) return; } try { backend.hubContact(false, false); } catch (RuntimeException ignored) {} }
        String msg = "hub closed the connection (" + code + (reason == null || reason.isEmpty() ? "" : " " + reason) + ")";
        boolean slow = code == CLOSE_BAD_HELLO || code == CLOSE_REPLACED || code == CLOSE_TOO_MANY;
        synchronized (this) {
            if (s != socket) return;
            if (slow) attempts = Math.max(attempts, backoff.maxAttempt());
        }
        onGone(s, msg, 0, slow);
    }

    private void onGone(Socket s, String error, int httpStatus) { onGone(s, error, httpStatus, false); }

    private void onGone(Socket s, String error, int httpStatus, boolean slow) {
        synchronized (this) {
            if (s != socket) return;
            boolean wasWelcomed = welcomed, viaLan = active != null && active != hub;
            socket = null;
            welcomed = false;
            cancelTimers();
            cancelRuns();
            boolean rejected = !viaLan && (httpStatus == 401 || httpStatus == 403); // only the public URL's word is final
            if (httpStatus == 401) try { backend.hubContact(false, false); } catch (RuntimeException ignored) {} // 403 alone may be an older hub's refusal
            lastError = rejected ? "hub rejected the node token (HTTP " + httpStatus + ")"
                    : viaLan && httpStatus > 0 ? "hub refused the connection (" + httpStatus + ")" // no word of the token
                    : httpStatus > 0 ? "hub refused the connection (HTTP " + httpStatus + "): " + error : error;
            if (viaLan && lastError != null) lastError = "LAN " + active.url + ": " + lastError;
            if (rejected) attempts = Math.max(attempts, backoff.maxAttempt());
            if (running && networkUp && viaLan && !wasWelcomed && !slow) {
                cand++; // the next candidate at once: another LAN endpoint, or the public URL
                connect();
            } else if (running && networkUp) {
                cand = 0;
                scheduleRetry();
            } else state = running ? State.OFFLINE : State.STOPPED;
        }
        fire();
    }

    private void onDiscovered(int gen, List<NodeProtocol.LanEndpoint> known, List<NodeProtocol.LanEndpoint> found) {
        synchronized (this) {
            if (gen != discoverGen || !running || !networkUp || socket != null) return; // answered already, or superseded
            List<NodeProtocol.LanEndpoint> extra = discovered(found, known);
            if (!extra.isEmpty()) {
                lastError = "remembered LAN endpoints failed; found the hub on the LAN at " + extra.get(0).url;
                lan = new java.util.ArrayList<>(lan);
                lan.addAll(endpoints(extra)); // the next welcome replaces the list with the hub's own
            }
            connect(); // cand == the old lan.size(): the first discovered endpoint, else the public URL
        }
        if (!Thread.holdsLock(this)) fire(); // a synchronous answer: the caller fires
    }

    private static boolean sameUrls(List<HubEndpoint> a, List<HubEndpoint> b) {
        if (a.size() != b.size()) return false;
        for (int i = 0; i < a.size(); i++)
            if (!a.get(i).url.equals(b.get(i).url) || !java.util.Objects.equals(a.get(i).certSha256, b.get(i).certSha256)) return false;
        return true;
    }

    /** Lock held: on the public URL with LAN endpoints known, checks every {@link #FAILBACK_MS} whether one is back. */
    private void scheduleFailback() {
        if (failback != null) { failback.cancel(); failback = null; }
        if (active != hub || lan.isEmpty()) return;
        final Socket s = socket;
        failback = timer.schedule(() -> {
            List<HubEndpoint> eps;
            synchronized (this) {
                if (socket != s || !welcomed || active != hub) return;
                if (inFlight > 0) { scheduleFailback(); return; } // switching drops the connection: wait for idle
                eps = new java.util.ArrayList<>(lan);
            }
            probeNext(s, eps, 0);
        }, failbackMs);
    }

    /** Lock held. */
    private void backOffFailback() { failbackMs = Math.min(failbackMs * 2, FAILBACK_MAX_MS); }

    private void probeNext(Socket s, List<HubEndpoint> eps, int i) {
        if (i >= eps.size()) { // no LAN endpoint answered: back off
            synchronized (this) {
                backOffFailback();
                if (socket == s) scheduleFailback();
            }
            return;
        }
        try {
            connector.probe(eps.get(i), ok -> {
                if (!ok) { probeNext(s, eps, i + 1); return; }
                synchronized (this) {
                    if (socket != s || !running || inFlight > 0) { if (socket == s) scheduleFailback(); return; }
                    drop(1000, "switching to the hub's LAN endpoint");
                    failbackTried = true;
                    attempts = 0;
                    cand = 0;
                    connect();
                }
                fire();
            });
        } catch (RuntimeException e) {
            probeNext(s, eps, i + 1);
        }
    }

    /** Lock held. */
    private void scheduleRetry() {
        long d = backoff.delayMs(attempts++);
        retryAtMs = clock.nowMs() + d;
        state = State.BACKOFF;
        retry = timer.schedule(() -> {
            synchronized (this) {
                if (!running || !networkUp || socket != null || state != State.BACKOFF) return;
                connect();
            }
            fire();
        }, d);
    }

    /** Lock held. */
    private void scheduleHeartbeat() {
        final Socket s = socket;
        heartbeat = timer.schedule(() -> {
            synchronized (this) {
                if (socket != s || !welcomed) return;
            }
            dev.kinherd.app.sealing.NodeSealing sealing = backend.sealing();
            s.send(NodeProtocol.withJobKey(NodeProtocol.heartbeat(reportedModels(), backend.queue(), backend.direct(), backend.protections()),
                    sealing == null ? null : sealing.heartbeatBundle())); // every heartbeat: a lost rotation is resent
            String retry = sealing == null ? null : sealing.retryProof(); // a refused or unanswered proof, once
            if (retry != null) s.send(retry);
            sendBenchmarks(false);
            boolean newFeatures;
            synchronized (this) { newFeatures = socket == s && !helloStreams && inFlight == 0; }
            if (newFeatures && backend.chatStream()) { // the chat engine finished loading after the hello: say so in a new one
                rehello();
                return;
            }
            synchronized (this) { if (socket == s) scheduleHeartbeat(); }
        }, heartbeatSec * 1000L);
    }

    /** Lock held: forgets the current socket (closing it) without scheduling anything. */
    private void drop(int code, String reason) {
        Socket s = socket;
        socket = null;
        welcomed = false;
        cancelTimers();
        cancelRuns();
        if (s != null) try { s.close(code, reason); } catch (RuntimeException ignored) {}
    }

    /** Lock held: the connection is gone, so its runs stop (the hub has already failed them). */
    private void cancelRuns() {
        for (dev.kinherd.app.chat.ChatModels.Job j : runs.values()) j.cancel();
        runs.clear();
    }

    private void cancelTimers() {
        if (rehello != null) { rehello.cancel(); rehello = null; } // the next connection says hello anyway
        if (failback != null) { failback.cancel(); failback = null; }
        if (heartbeat != null) { heartbeat.cancel(); heartbeat = null; }
        if (handshake != null) { handshake.cancel(); handshake = null; }
    }

    private void cancelRetry() {
        if (retry != null) { retry.cancel(); retry = null; }
    }

    // ---- jobs ----

    private void dispatch(Socket s, NodeProtocol.Run r) {
        String hn, path;
        dev.kinherd.app.chat.ChatModels.Job job;
        synchronized (this) {
            if (s != socket || !welcomed) {
                if (s == socket) s.send(NodeProtocol.error(r.id, 503, "unavailable", "node has not been welcomed yet"));
                return;
            }
            if (runs.containsKey(r.id)) { // a misbehaving hub: the running job keeps its entry (and its cancel)
                s.send(NodeProtocol.error(r.id, 409, "duplicate_run", "a run with this id is already running on the node"));
                return;
            }
            int limit = hubLimit > 0 ? Math.min(hubLimit, maxInFlight) : maxInFlight;
            if (inFlight >= limit) {
                rejectedBusy++;
                s.send(NodeProtocol.error(r.id, 429, "busy", "node is busy (" + inFlight + " jobs running), retry shortly"));
                return;
            }
            inFlight++;
            dev.kinherd.app.chat.ChatModels.Job[] self = new dev.kinherd.app.chat.ChatModels.Job[1];
            job = new dev.kinherd.app.chat.ChatModels.Job(r.stream && helloStreams ? chunk -> {
                if (self[0].cancelled()) return false;                  // the hub cancelled: no chunk follows its cancel
                synchronized (this) { if (s != socket) return false; } // the hub has already failed this request
                return s.send(NodeProtocol.chunk(r.id, chunk));         // false: the send buffer is full, stop
            } : null);
            self[0] = job;
            runs.put(r.id, job);
            hn = hubName == null ? "hub" : hubName;
            // The hub says how the job got here; an older hub does not, but a link on the public URL is never local.
            path = r.path != null ? r.path : active == null || active == hub ? dev.kinherd.app.api.RecentJobs.HUB_PUBLIC : null;
        }
        String p = path;
        try {
            jobs.execute(() -> runJob(s, r, hn, p, job));
        } catch (RejectedExecutionException e) {
            synchronized (this) { inFlight--; rejectedBusy++; if (runs.get(r.id) == job) runs.remove(r.id); }
            s.send(NodeProtocol.error(r.id, 429, "busy", "node is busy, retry shortly"));
        }
    }

    private void runJob(Socket s, NodeProtocol.Run r, String hn, String path, dev.kinherd.app.chat.ChatModels.Job job) {
        Answer a;
        try {
            a = dev.kinherd.app.sealing.Sealing.isContentType(r.contentType) ? runSealed(r, hn, path) // sealed: never streamed
                    : backend.run(hn, r.model, r.contentType, r.body, path, r.otherOwner, job);
        } catch (RuntimeException | StackOverflowError e) { // a hostile body (deeply nested chat JSON) never kills the node
            a = new Answer(500, null);
        }
        String frame = a.json == null ? NodeProtocol.error(r.id, 500, "internal", "job failed on the node")
                : NodeProtocol.result(r.id, a.status, a.json, a.retryAfter, a.usage);
        synchronized (this) {
            inFlight--;
            if (runs.get(r.id) == job) runs.remove(r.id);
            if (a.status == 200) served++; else failed++;
            if (s == socket) s.send(frame); // a result for a dead socket is dropped: the hub has already failed that request
            if (rehello != null && inFlight == 0) redial(); // after the send, in one block: no result is cut off
        }
        fire();
    }

    /** A sealed job (docs/E2E.md §6): opened with the job key, run like any job, answered sealed. */
    private Answer runSealed(NodeProtocol.Run r, String hn, String path) {
        dev.kinherd.app.sealing.NodeSealing sealing = backend.sealing();
        if (sealing == null) return new Answer(409, dev.kinherd.app.sealing.NodeSealing.error("job_key_unknown", "this node takes no sealed jobs"));
        String bound; // the one name the hub says this request is bound to, never a fallback (docs/E2E.md §3)
        synchronized (this) { bound = NodeProtocol.BIND_ALIAS.equals(r.bind) ? sealAlias : nodeName; } // no alias known: opens nothing
        dev.kinherd.app.sealing.NodeSealing.Inner inner = (ct, body) -> {
            // a chat model: one piece, never streamed; sealed, so its answer may carry the caller's cache ticket
            Answer a = backend.run(hn, r.model, ct, body, path, r.otherOwner, new dev.kinherd.app.chat.ChatModels.Job(null, true));
            return new dev.kinherd.app.sealing.NodeSealing.Result(a.status, a.json, a.retryAfter, a.usage);
        };
        dev.kinherd.app.sealing.NodeSealing.Result res = r.buyer == null ? sealing.serve(bound, r.model, "", r.body, inner)
                : NodeProtocol.BIND_ALIAS.equals(r.bind) ? sealing.serveBuyer(r.buyer, r.alias, r.model, r.body, inner) // that buyer's keys and alias only
                : new dev.kinherd.app.sealing.NodeSealing.Result(409, dev.kinherd.app.sealing.NodeSealing.error("job_key_unknown", "no per-buyer job key for this run"), 0);
        return new Answer(res.status, res.json, res.retryAfter, res.usage);
    }

    private void sendBenchmarks(boolean onDemand) {
        Socket s;
        synchronized (this) {
            if (socket == null || !welcomed) return;
            s = socket;
        }
        JSONArray due = bench.due(backend.stats(), clock.nowMs(), onDemand);
        if (due.length() > 0) s.send(NodeProtocol.benchmark(due));
    }

    // ---- status ----

    /** Point-in-time view for the status screen. */
    public static final class Status {
        public final State state;
        public final String url, hubName, nodeName, lastError;
        public final long served, failed, busy, backoffSeconds, connectedSeconds;
        public final int inFlight;
        /** Connected but waiting for a hub admin to approve this node. */
        public final boolean pending;
        /** {@link #url} is one of the hub's LAN endpoints (not the public URL). */
        public final boolean lan;

        Status(State state, String url, String hubName, String nodeName, String lastError, long served, long failed, long busy,
               long backoffSeconds, long connectedSeconds, int inFlight, boolean pending, boolean lan) {
            this.pending = pending;
            this.lan = lan;
            this.state = state; this.url = url; this.hubName = hubName; this.nodeName = nodeName; this.lastError = lastError; this.served = served;
            this.failed = failed; this.busy = busy; this.backoffSeconds = backoffSeconds; this.connectedSeconds = connectedSeconds;
            this.inFlight = inFlight;
        }

        /** e.g. "connected to home-hub", "backoff 8 s", "connecting", "no network". */
        public String headline() {
            switch (state) {
                case CONNECTED: return "connected to " + (hubName == null ? "hub" : hubName) + (lan ? " (LAN)" : "") + (pending ? " · waiting for approval on the hub" : "");
                case BACKOFF: return "backoff " + backoffSeconds + " s";
                default: return state.label;
            }
        }
    }

    public synchronized Status status() {
        long now = clock.nowMs();
        return new Status(state, (active == null ? hub : active).url, hubName, nodeName, lastError, served, failed, rejectedBusy,
                state == State.BACKOFF ? Math.max(0, (retryAtMs - now + 999) / 1000) : 0,
                state == State.CONNECTED ? (now - connectedAtMs) / 1000 : 0, inFlight, state == State.CONNECTED && pending,
                active != null && active != hub);
    }

    /** Multi-line text for the status screen. */
    public String describe() {
        Status s = status();
        StringBuilder b = new StringBuilder("Model node · hub link (websocket): ").append(s.headline())
                .append("\nHub: ").append(s.url).append(s.hubName == null ? "" : " (" + s.hubName + ")").append(s.lan ? " · LAN" : "")
                .append(s.nodeName == null ? "" : "\nRegistered as: " + s.nodeName)
                .append(backend.sealing() == null ? "" : "\nSealing key: " + backend.sealing().shortFingerprint() + " (" + backend.sealing().mode() + ")"
                        + (backend.sealing().proofState().isEmpty() ? "" : " · " + backend.sealing().proofState()))
                .append("\nJobs served: ").append(s.served).append(s.failed > 0 ? ", failed " + s.failed : "")
                .append(s.busy > 0 ? ", refused busy " + s.busy : "").append(s.inFlight > 0 ? ", running " + s.inFlight : "");
        if (s.lastError != null) b.append("\nLast error: ").append(s.lastError);
        return b.toString();
    }

    private void fire() {
        Listener l = listener;
        if (l != null) try { l.changed(this); } catch (RuntimeException ignored) {}
    }
}
