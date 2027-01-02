// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.llm;

import dev.kinherd.app.chat.ChatModels;
import dev.kinherd.app.model.ModelManifest;
import dev.kinherd.app.model.ModelPackage;
import dev.kinherd.app.node.NodeProtocol;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.io.IOException;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.ScheduledFuture;
import java.util.concurrent.Semaphore;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicInteger;

/**
 * The phone build's {@link ChatModels}: one {@link LlamaEngine} per chat package, loaded in the background, and one
 * request at a time on the device (all models share the CPU). Hub jobs wait in a queue of {@code queueSize}, then get
 * 429 {@code busy}; the on-device endpoint ({@link LocalChatEndpoint}) never waits (503). Jobs of other owners never
 * wait either and let the owner's go first ({@link #runOther}).
 */
public final class ChatHost implements ChatModels {
    /** The engine as the host uses it (a seam for tests). */
    interface Engine {
        /** One answer; with a sink the chunks stream to it while it generates. */
        /** {@code scope}: whose KV cache (see {@link LlamaEngine#complete(String, LlamaEngine.ChunkSink, String)}). */
        String complete(String body, LlamaEngine.ChunkSink sink, String scope) throws LlamaException;
        void cancel();
        void close();
        /** The engine's facts (JSON), or null when it has none. */
        default String info() { return null; }
    }

    interface Opener { Engine open(ModelPackage pkg, LlamaEngine.Config cfg) throws LlamaException; }

    static final class Slot {
        final ModelPackage pkg;
        final LlamaEngine.Config cfg;
        volatile String state = "loading", error;
        volatile Engine engine;
        /** Decode tokens per second of the last answer (the engine's timings), NaN before the first. */
        volatile double lastTps = Double.NaN;
        /** Signs this engine's cache tickets; new with each engine load, so a reload ends every ticket. */
        volatile byte[] ticketKey;
        Slot(ModelPackage pkg, LlamaEngine.Config cfg) { this.pkg = pkg; this.cfg = cfg; }
    }

    private final Map<String, Slot> slots = new LinkedHashMap<>();
    private final Options opts;
    private final Log log;
    private final Semaphore engineLock = new Semaphore(1, true);
    private final AtomicInteger waiting = new AtomicInteger();
    /** After the endpoint told the owner "busy": until when (nanoTime) no job of another owner starts, so a retry gets in. */
    private volatile long ownerTurnUntil = System.nanoTime();
    private static final long OWNER_TURN_NS = TimeUnit.SECONDS.toNanos(5);
    private final ExecutorService loader = Executors.newSingleThreadExecutor(r -> daemon(r, "chat-load"));
    private final ScheduledExecutorService watchdog = Executors.newSingleThreadScheduledExecutor(r -> daemon(r, "chat-timeout"));
    private volatile LocalChatEndpoint endpoint;
    private volatile String endpointProblem;
    private volatile boolean closed;

    /** Reflective entry point of {@link ChatModels#create}: loads the engines and starts the on-device endpoint. */
    public static ChatModels create(List<ModelPackage> pkgs, Options opts, Log log) {
        ChatHost h = new ChatHost(pkgs, opts, log, (p, c) -> {
            String[] why = new String[1];
            LlamaEngine.Drafter d = drafter(p, availableMB(), why);
            if (why[0] != null) log.line("chat model " + p.id() + ": " + why[0]);
            LlamaEngine e = LlamaEngine.open(p.modelFile, p.manifest.sha256, adapter(p), d, c);
            return new Engine() {
                @Override public String complete(String body, LlamaEngine.ChunkSink sink, String scope) throws LlamaException { return e.complete(body, sink, scope); }
                @Override public void cancel() { e.cancel(); }
                @Override public void close() { e.close(); }
                @Override public String info() { try { return e.info(); } catch (LlamaException x) { return null; } }
            };
        });
        h.load();
        if (h.slots.isEmpty()) return h; // no chat package: no endpoint
        try {
            h.endpoint = LocalChatEndpoint.start(h, opts.endpointPort, opts.privateDir);
            log.line("chat: on-device endpoint on http://127.0.0.1:" + opts.endpointPort + "/v1 (new bearer token in "
                    + LocalChatEndpoint.TOKEN_FILE + ")");
        } catch (IOException e) {
            h.endpointProblem = "chat endpoint: " + e.getMessage() + " (not started; its token file was removed)";
            log.line(h.endpointProblem);
        }
        return h;
    }

    ChatHost(List<ModelPackage> pkgs, Options opts, Log log, Opener opener) {
        this.opts = opts;
        this.log = log;
        this.opener = opener;
        for (ModelPackage p : pkgs) if (p.manifest.isChat()) slots.put(p.id(), new Slot(p, config(p.manifest.llm)));
    }

    private final Opener opener;

    /** The package's LoRA adapter ({@code llm.lora}, pinned by its signed files[] hash), or null. */
    static LlamaEngine.Adapter adapter(ModelPackage p) {
        ModelManifest.Llm l = p.manifest.llm;
        return l == null || l.lora == null ? null : new LlamaEngine.Adapter(new java.io.File(p.dir, l.lora), l.loraSha256, l.scale());
    }

    /** Free memory the drafter must leave besides itself (its context and compute buffers are a few MB). */
    static final long MTP_HEADROOM_MB = 512;

    /**
     * The package's MTP drafter ({@code llm.mtp}, pinned by its signed files[] hash), or null: none in the package, or
     * memory is tight ({@code availableMB} below the drafter's size plus {@link #MTP_HEADROOM_MB}; -1: unknown, then
     * the drafter is tried and the engine runs without it if it cannot load). {@code why[0]}: the reason it is not used.
     */
    static LlamaEngine.Drafter drafter(ModelPackage p, long availableMB, String[] why) {
        ModelManifest.Llm l = p.manifest.llm;
        if (l == null || l.mtp == null) return null;
        java.io.File f = new java.io.File(p.dir, l.mtp);
        long needMB = (f.length() + (1 << 20) - 1) / (1 << 20) + MTP_HEADROOM_MB;
        if (availableMB >= 0 && availableMB < needMB) {
            why[0] = "MTP drafter off: memory is tight (" + availableMB + " MB available, it needs " + needMB + " MB)";
            return null;
        }
        return new LlamaEngine.Drafter(f, l.mtpSha256, l.draft());
    }

    /** MemAvailable of /proc/meminfo in MB, or -1 when it cannot be read. */
    static long availableMB() {
        try { return memAvailableMB(new String(java.nio.file.Files.readAllBytes(java.nio.file.Paths.get("/proc/meminfo")), java.nio.charset.StandardCharsets.US_ASCII)); }
        catch (IOException | RuntimeException e) { return -1; }
    }

    static long memAvailableMB(String meminfo) {
        for (String line : meminfo.split("\n")) {
            if (!line.startsWith("MemAvailable:")) continue;
            String[] f = line.substring(13).trim().split("\\s+");
            try { return Long.parseLong(f[0]) / 1024; } catch (NumberFormatException e) { return -1; }
        }
        return -1;
    }

    /** The engine settings of a package: its {@code llm} block over the defaults (4096 ctx, 4 threads, q8_0). */
    static LlamaEngine.Config config(ModelManifest.Llm l) {
        LlamaEngine.Config d = LlamaEngine.Config.defaults();
        int ctx = l.contextSize > 0 ? l.contextSize : d.contextSize;
        return new LlamaEngine.Config(ctx, l.threads > 0 ? l.threads : d.threads, l.batch > 0 ? l.batch : d.batch,
                l.kvType != null ? l.kvType : d.kvType, l.maxTokens > 0 ? l.maxTokens : Math.min(d.maxTokens, ctx), l.cpuMask, l.gpuLayers);
    }

    /** Opens every engine, one after the other, on the loader thread. */
    void load() {
        for (Slot s : slots.values()) loader.execute(() -> {
            if (closed) return;
            long t0 = System.currentTimeMillis();
            try {
                Engine e = opener.open(s.pkg, s.cfg);
                String notes = threadsNote(e) + mtpNote(e); // before the first request: one may tune the threads again
                synchronized (s) {
                    if (closed || "revoked".equals(s.state)) { e.close(); return; }
                    s.ticketKey = ChatRequest.newTicketKey();
                    s.engine = e;
                    s.state = "loaded";
                }
                log.line("chat model " + s.pkg.id() + " loaded in " + (System.currentTimeMillis() - t0) + " ms (llama.cpp, ctx " + s.cfg.contextSize + notes + ")");
            } catch (LlamaException | RuntimeException e) {
                if (closed) return; // close() stopped the load
                s.state = "failed";
                s.error = e.getMessage();
                log.line("chat model " + s.pkg.id() + " failed to load: " + e.getMessage());
            }
        });
    }

    /** ", 2 threads on 4-5, prompt 4 threads (tuned, CPUs 0-5)": the tuner's choice from the engine's info, or "". */
    static String threadsNote(Engine e) {
        try {
            String i = e.info();
            if (i == null) return "";
            org.json.JSONObject t = new org.json.JSONObject(i).optJSONObject("tune");
            if (t == null) return "";
            String prompt = t.optString("chosenPrompt", "");
            return ", " + t.optString("chosen") + (prompt.isEmpty() || prompt.equals(t.optString("chosen")) ? "" : ", prompt " + prompt)
                    + " (tuned, CPUs " + t.optString("allowedCpus") + ")";
        } catch (org.json.JSONException | RuntimeException x) {
            return "";
        }
    }

    /** ", MTP draft 3" or ", MTP off: why" from the engine's info; "" without a drafter. */
    static String mtpNote(Engine e) {
        try {
            String i = e.info();
            if (i == null) return "";
            JSONObject o = new JSONObject(i);
            String m = o.optString("mtp", "");
            if (m.isEmpty()) return "";
            return m.equals("on") ? ", MTP draft " + o.optInt("mtpDraft") : ", MTP " + m;
        } catch (JSONException | RuntimeException x) {
            return "";
        }
    }

    /** Waits until every engine has loaded or failed (tests). */
    void awaitLoaded(long ms) throws InterruptedException {
        loader.submit(() -> {});
        long end = System.currentTimeMillis() + ms;
        for (Slot s : slots.values()) while ("loading".equals(s.state) && System.currentTimeMillis() < end) Thread.sleep(10);
    }

    /** Hub jobs waiting for the engine (tests). */
    int waiting() { return waiting.get(); }

    @Override public String endpointProblem() { return endpointProblem; }

    @Override public boolean has(String id) { return id != null && slots.containsKey(id); }

    @Override public String version(String id) { Slot s = id == null ? null : slots.get(id); return s == null ? null : s.pkg.manifest.version; }

    @Override public String manifestSha256(String id) {
        Slot s = id == null ? null : slots.get(id);
        return s == null ? null : NodeProtocol.signedSum(s.pkg.manifest, opts.manifestSums);
    }

    /** Unloads a model the revocation list names; it stays refused until the node restarts with a list that does not. */
    private void revoke(Slot s) {
        synchronized (s) {
            if ("revoked".equals(s.state)) return;
            s.state = "revoked";
        }
        s.error = "revoked by the hub's revocation list";
        log.line("chat model " + s.pkg.id() + " revoked: unloading");
        loader.execute(() -> { // after the running request, if any
            engineLock.acquireUninterruptibly();
            try { Engine e = s.engine; s.engine = null; if (e != null) e.close(); }
            finally { engineLock.release(); }
        });
    }

    @Override public JSONArray models() {
        JSONArray a = new JSONArray();
        try {
            for (Slot s : slots.values()) {
                ModelManifest m = s.pkg.manifest;
                a.put(new JSONObject().put("id", m.id).put("version", m.version).put("task", m.task.wire)
                        .put("backend", "loaded".equals(s.state) ? "llama.cpp-cpu" : JSONObject.NULL).put("state", s.state)
                        .put("name", m.name).put("memoryMB", m.memoryMB).put("input", m.inputSummary()).put("output", m.outputSummary())
                        .put("contextSize", s.cfg.contextSize).putOpt("manifestSha256", manifestSha256(m.id)));
            }
        } catch (JSONException e) { throw new IllegalStateException(e); }
        return a;
    }

    /** Model ids, in package order (the endpoint's /v1/models). */
    List<String> ids() { return new java.util.ArrayList<>(slots.keySet()); }

    @Override public Result run(String id, byte[] body) { return run(id, body, true, null); }

    @Override public Result run(String id, byte[] body, Job job) { return run(id, body, true, job); }

    @Override public Result runOther(String id, byte[] body, Job job) { return run(id, body, true, job, true); }

    @Override public boolean streams() {
        for (Slot s : slots.values()) if ("loaded".equals(s.state) && s.engine != null) return true;
        return false;
    }

    @Override public List<Status> status() {
        List<Status> out = new java.util.ArrayList<>();
        for (Slot s : slots.values())
            out.add(new Status(s.pkg.id(), s.pkg.manifest.version, s.state, s.error, s.cfg.contextSize, s.lastTps));
        return out;
    }

    /** How long a queued hub job sleeps between looks at its cancel flag. */
    private static final long WAIT_SLICE_MS = 200;

    /**
     * One chat job. {@code queue}: wait for a busy engine (hub jobs) or answer 503 at once (the endpoint). {@code job}
     * (or null): the chunk sink and the cancel; a cancelled job answers 499 {@code cancelled}.
     */
    Result run(String id, byte[] body, boolean queue, Job job) { return run(id, body, queue, job, false); }

    /** Whether a job of the owner waits (only those do) or the endpoint has the next turn: no job of another owner starts. */
    private boolean ownerFirst() { return waiting.get() > 0 || ownerTurnUntil - System.nanoTime() > 0; }

    /** {@code other}: a hub job of another owner ({@link #runOther}). */
    private Result run(String id, byte[] body, boolean queue, Job job, boolean other) {
        Slot s = slots.get(id);
        if (s == null) return error(404, "model_not_found", "no chat model \"" + id + "\" on this node", 0);
        if (opts.revoked != null && opts.revoked.test(id, s.pkg.manifest.version)) revoke(s);
        if ("revoked".equals(s.state)) return error(503, "unavailable", "chat model " + id + " is revoked", 60);
        if ("loading".equals(s.state)) return error(503, "unavailable", "chat model " + id + " is still loading", 5);
        if (s.engine == null) return error(503, "unavailable", "chat model " + id + " failed to load: " + s.error, 0);
        String req;
        String[] presented = new String[1]; // the request's cache_ticket, from the same parse
        try { req = ChatRequest.engineBody(body, id, other ? Math.min(s.cfg.maxTokens, OTHER_OWNER_MAX_TOKENS) : s.cfg.maxTokens, presented); }
        catch (LlamaException e) { return error(e.status, e.code, e.getMessage(), 0); }
        catch (StackOverflowError e) { return error(400, "bad_request", "body too deeply nested", 0); }
        // before the lock: to hold it, if only to give it back, is a "busy" for the endpoint; after it: the turn may be new
        boolean got = !(other && ownerFirst()) && engineLock.tryAcquire();
        if (other) {
            if (got && ownerFirst()) {
                engineLock.release();
                got = false;
            }
            if (!got) return error(429, "busy", "the chat engine is busy, retry shortly", 1);
        }
        if (!got && queue) {
            if (waiting.incrementAndGet() > opts.queueSize) {
                waiting.decrementAndGet();
                return error(429, "busy", "the chat engine is busy, retry shortly", 1);
            }
            long end = System.nanoTime() + TimeUnit.SECONDS.toNanos(opts.timeoutSeconds);
            try {
                while (!got && (job == null || !job.cancelled()) && System.nanoTime() < end)
                    got = engineLock.tryAcquire(Math.min(WAIT_SLICE_MS, Math.max(1, TimeUnit.NANOSECONDS.toMillis(end - System.nanoTime()))), TimeUnit.MILLISECONDS);
            }
            catch (InterruptedException e) { Thread.currentThread().interrupt(); }
            finally { waiting.decrementAndGet(); }
            if (!got && job != null && job.cancelled()) return cancelled();
            if (!got) return error(429, "busy", "the chat engine is busy, retry shortly", 1);
        }
        if (!queue) ownerTurnUntil = System.nanoTime() + (got ? 0 : OWNER_TURN_NS);
        if (!got) return error(503, "busy", "the chat engine is answering another request", 1);
        Engine e = s.engine; // null: closed or revoked while this job waited
        if (closed || e == null || "revoked".equals(s.state)) { engineLock.release(); return error(503, "unavailable", "chat engine closed", 0); }
        if (job != null && !job.running(e::cancel)) { engineLock.release(); return cancelled(); }
        boolean[] timedOut = {false};
        ScheduledFuture<?> dog = watchdog.schedule(() -> { timedOut[0] = true; e.cancel(); }, opts.timeoutSeconds, TimeUnit.SECONDS);
        Job.Sink sink = job == null ? null : job.sink();
        try {
            // KV cache scope: the owner's endpoint; a sealed hub job with its cache ticket (a new one when it brings
            // none that fits), which only the caller can read and send back; any other hub job none (public prefix only)
            String ticket = null, scope;
            if (!queue) scope = LlamaEngine.SCOPE_OWNER;
            else if (job != null && job.sealed()) {
                byte[] key = s.ticketKey;
                // only a ticket this engine issued: a made-up or shared-by-design one never joins another scope
                ticket = ChatRequest.validCacheTicket(key, presented[0]) ? presented[0] : ChatRequest.newCacheTicket(key);
                scope = LlamaEngine.scopeOfTicket(ticket);
            } else scope = LlamaEngine.SCOPE_NONE;
            String out = e.complete(req, sink == null ? null : sink::chunk, scope);
            s.lastTps = ChatRequest.decodeSpeed(out, s.lastTps);
            if (ticket != null) out = ChatRequest.withCacheTicket(out, ticket);
            String line = ChatRequest.jobLine(out, !queue ? "owner" : ticket != null ? "sealed" : "hub");
            if (line != null) log.line("chat job " + id + ": " + line);
            return new Result(200, out, ChatRequest.usage(out), 0);
        } catch (LlamaException ex) {
            if (ex.status == 499 && timedOut[0]) return error(504, "timeout", "the answer took longer than " + opts.timeoutSeconds + " s", 0);
            if (ex.status == 499) return cancelled();
            return error(ex.status, ex.code, ex.getMessage(), ex.status == 503 ? 5 : 0);
        } finally {
            dog.cancel(false);
            if (job != null) job.running(null); // a late cancel no longer reaches the engine (and the next request)
            engineLock.release();
        }
    }

    /** How long {@link #close} waits for a load in progress; below the time the next core waits for this one. */
    private static final long LOAD_STOP_S = 45;

    /** Stops the loads and the running answer and returns when both have ended, so the next host never loads beside this one. */
    @Override public void close() {
        closed = true;
        LocalChatEndpoint ep = endpoint;
        if (ep != null) ep.stop();
        loader.shutdownNow();
        for (Slot s : slots.values()) { Engine e = s.engine; if (e != null) e.cancel(); }
        try { loader.awaitTermination(LOAD_STOP_S, TimeUnit.SECONDS); } catch (InterruptedException e) { Thread.currentThread().interrupt(); }
        engineLock.acquireUninterruptibly(); // the running request returns before its engine goes away
        try {
            for (Slot s : slots.values()) { Engine e = s.engine; s.engine = null; if (e != null) e.close(); }
        } finally {
            engineLock.release();
        }
        watchdog.shutdownNow();
    }

    /** The answer of a run its caller cancelled (the hub's cancel frame, or the link or client went away). */
    static Result cancelled() { return error(499, "cancelled", "cancelled", 0); }

    static Result error(int status, String code, String message, int retryAfter) {
        try {
            return new Result(status, new JSONObject().put("error", new JSONObject().put("code", code).put("message", message)).toString(), null, retryAfter);
        } catch (JSONException e) { throw new IllegalStateException(e); }
    }

    private static Thread daemon(Runnable r, String name) { Thread t = new Thread(r, name); t.setDaemon(true); return t; }
}
