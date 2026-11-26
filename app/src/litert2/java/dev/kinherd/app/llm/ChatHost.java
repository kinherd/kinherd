// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.llm;

import dev.kinherd.app.chat.ChatModels;
import dev.kinherd.app.model.ModelManifest;
import dev.kinherd.app.model.ModelPackage;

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
 * 429 {@code busy}; the on-device endpoint ({@link LocalChatEndpoint}) never waits (503). Jobs of other owners are
 * refused: the node announces its chat models without a manifest digest, so the hub offers them to their owner only.
 */
public final class ChatHost implements ChatModels {
    /** The engine as the host uses it (a seam for tests). */
    interface Engine {
        String complete(String body) throws LlamaException;
        void cancel();
        void close();
    }

    interface Opener { Engine open(ModelPackage pkg, LlamaEngine.Config cfg) throws LlamaException; }

    static final class Slot {
        final ModelPackage pkg;
        final LlamaEngine.Config cfg;
        volatile String state = "loading", error;
        volatile Engine engine;
        Slot(ModelPackage pkg, LlamaEngine.Config cfg) { this.pkg = pkg; this.cfg = cfg; }
    }

    private final Map<String, Slot> slots = new LinkedHashMap<>();
    private final Options opts;
    private final Log log;
    private final Semaphore engineLock = new Semaphore(1, true);
    private final AtomicInteger waiting = new AtomicInteger();
    private final ExecutorService loader = Executors.newSingleThreadExecutor(r -> daemon(r, "chat-load"));
    private final ScheduledExecutorService watchdog = Executors.newSingleThreadScheduledExecutor(r -> daemon(r, "chat-timeout"));
    private volatile LocalChatEndpoint endpoint;
    private volatile String endpointProblem;
    private volatile boolean closed;

    /** Reflective entry point of {@link ChatModels#create}: loads the engines and starts the on-device endpoint. */
    public static ChatModels create(List<ModelPackage> pkgs, Options opts, Log log) {
        ChatHost h = new ChatHost(pkgs, opts, log, (p, c) -> {
            LlamaEngine e = LlamaEngine.open(p.modelFile, p.manifest.sha256, c);
            return new Engine() {
                @Override public String complete(String body) throws LlamaException { return e.complete(body, null); }
                @Override public void cancel() { e.cancel(); }
                @Override public void close() { e.close(); }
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

    /** The engine settings of a package: its {@code llm} block over the defaults (4096 ctx, 4 threads, q8_0). */
    static LlamaEngine.Config config(ModelManifest.Llm l) {
        LlamaEngine.Config d = LlamaEngine.Config.defaults();
        int ctx = l.contextSize > 0 ? l.contextSize : d.contextSize;
        return new LlamaEngine.Config(ctx, l.threads > 0 ? l.threads : d.threads, l.batch > 0 ? l.batch : d.batch,
                l.kvType != null ? l.kvType : d.kvType, l.maxTokens > 0 ? l.maxTokens : Math.min(d.maxTokens, ctx));
    }

    /** Opens every engine, one after the other, on the loader thread. */
    void load() {
        for (Slot s : slots.values()) loader.execute(() -> {
            if (closed) return;
            long t0 = System.currentTimeMillis();
            try {
                Engine e = opener.open(s.pkg, s.cfg);
                if (closed) { e.close(); return; }
                s.engine = e;
                s.state = "loaded";
                log.line("chat model " + s.pkg.id() + " loaded in " + (System.currentTimeMillis() - t0) + " ms (llama.cpp, ctx " + s.cfg.contextSize + ")");
            } catch (LlamaException | RuntimeException e) {
                s.state = "failed";
                s.error = e.getMessage();
                log.line("chat model " + s.pkg.id() + " failed to load: " + e.getMessage());
            }
        });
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

    /** Unloads a model the revocation list names; it stays refused until the node restarts with a list that does not. */
    private void revoke(Slot s) {
        if ("revoked".equals(s.state)) return;
        s.state = "revoked";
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
                        .put("contextSize", s.cfg.contextSize));
            }
        } catch (JSONException e) { throw new IllegalStateException(e); }
        return a;
    }

    /** Model ids, in package order (the endpoint's /v1/models). */
    List<String> ids() { return new java.util.ArrayList<>(slots.keySet()); }

    @Override public Result run(String id, byte[] body) { return run(id, body, true); }

    /** One chat job. {@code queue}: wait for a busy engine (hub jobs) or answer 503 at once (the endpoint). */
    Result run(String id, byte[] body, boolean queue) {
        Slot s = slots.get(id);
        if (s == null) return error(404, "model_not_found", "no chat model \"" + id + "\" on this node", 0);
        if (opts.revoked != null && opts.revoked.test(id, s.pkg.manifest.version)) revoke(s);
        if ("revoked".equals(s.state)) return error(503, "unavailable", "chat model " + id + " is revoked", 60);
        if ("loading".equals(s.state)) return error(503, "unavailable", "chat model " + id + " is still loading", 5);
        if (s.engine == null) return error(503, "unavailable", "chat model " + id + " failed to load: " + s.error, 0);
        String req;
        try { req = ChatRequest.engineBody(body, id, s.cfg.maxTokens); }
        catch (LlamaException e) { return error(e.status, e.code, e.getMessage(), 0); }
        catch (StackOverflowError e) { return error(400, "bad_request", "body too deeply nested", 0); }
        boolean got = engineLock.tryAcquire();
        if (!got && queue) {
            if (waiting.incrementAndGet() > opts.queueSize) {
                waiting.decrementAndGet();
                return error(429, "busy", "the chat engine is busy, retry shortly", 1);
            }
            try { got = engineLock.tryAcquire(opts.timeoutSeconds, TimeUnit.SECONDS); }
            catch (InterruptedException e) { Thread.currentThread().interrupt(); }
            finally { waiting.decrementAndGet(); }
            if (!got) return error(429, "busy", "the chat engine is busy, retry shortly", 1);
        }
        if (!got) return error(503, "busy", "the chat engine is answering another request", 1);
        Engine e = s.engine;
        boolean[] timedOut = {false};
        ScheduledFuture<?> dog = watchdog.schedule(() -> { timedOut[0] = true; e.cancel(); }, opts.timeoutSeconds, TimeUnit.SECONDS);
        try {
            if (closed || e != s.engine || "revoked".equals(s.state)) return error(503, "unavailable", "chat engine closed", 0);
            String out = e.complete(req);
            return new Result(200, out, ChatRequest.usage(out), 0);
        } catch (LlamaException ex) {
            if (ex.status == 499 && timedOut[0]) return error(504, "timeout", "the answer took longer than " + opts.timeoutSeconds + " s", 0);
            return error(ex.status, ex.code, ex.getMessage(), ex.status == 503 ? 5 : 0);
        } finally {
            dog.cancel(false);
            engineLock.release();
        }
    }

    @Override public void close() {
        closed = true;
        LocalChatEndpoint ep = endpoint;
        if (ep != null) ep.stop();
        loader.shutdownNow();
        for (Slot s : slots.values()) { Engine e = s.engine; if (e != null) e.cancel(); }
        engineLock.acquireUninterruptibly(); // the running request returns before its engine goes away
        try {
            for (Slot s : slots.values()) { Engine e = s.engine; s.engine = null; if (e != null) e.close(); }
        } finally {
            engineLock.release();
        }
        watchdog.shutdownNow();
    }

    static Result error(int status, String code, String message, int retryAfter) {
        try {
            return new Result(status, new JSONObject().put("error", new JSONObject().put("code", code).put("message", message)).toString(), null, retryAfter);
        } catch (JSONException e) { throw new IllegalStateException(e); }
    }

    private static Thread daemon(Runnable r, String name) { Thread t = new Thread(r, name); t.setDaemon(true); return t; }
}
