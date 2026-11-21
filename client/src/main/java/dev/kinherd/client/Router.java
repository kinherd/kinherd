// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.client;

import android.graphics.Bitmap;

import java.io.IOException;
import java.io.InterruptedIOException;
import java.net.SocketTimeoutException;
import java.util.ArrayList;
import java.util.Collections;
import java.util.HashSet;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.atomic.AtomicLong;
import java.util.function.LongSupplier;

/**
 * Nearest-path selection, free of Android calls so it runs in JVM tests. Transports are given nearest first (IPC,
 * then hubs in configuration order). For a model it tries, in order:
 * <ol>
 *   <li>same-device IPC: the cached path if it is IPC, then an IPC gateway that has the model installed;</li>
 *   <li>the {@link DirectPath} (a ticketed run straight to a LAN node, docs/DIRECT.md), if configured;</li>
 *   <li>the relay: the path cached for that model (if it fails, the cache entry is dropped and resolution
 *       continues), every transport that lists the model as installed on itself ({@code "location":"local"}), then
 *       every transport that lists it on one of its peers (the gateway forwards);</li>
 *   <li>the app's {@link Fallback};</li>
 * </ol>
 * and otherwise throws {@link GatewayUnavailableException} with one reason per path. A required version filters
 * listings and is re-checked on each result. Model listings are cached ({@code listTtlMs}, failures for
 * {@code failTtlMs} so an unreachable gateway does not cost a connect timeout on every call), and the chosen path for
 * {@code chosenTtlMs} so a nearer path that appears later is picked up. {@link #invalidateAll} (network change)
 * clears everything; results of requests that started before it are not cached. Thread-safe; runs are not serialised.
 */
final class Router {
    /** The direct LAN path ({@link DirectClient}). */
    interface DirectPath {
        /**
         * Runs {@code modelId} directly on a nearby node; null when no direct path worked (reasons appended to
         * {@code attempts}; a hub that refused for credits / price sets {@code pay[0]}, thrown when no other path
         * serves the call). Throws only for a thread interrupt.
         */
        Result run(String modelId, String version, Bitmap bitmap, List<String> attempts, PaymentRequiredException[] pay) throws IOException;
        /** Forgets cached routes (network change). */
        void invalidate();
    }

    private static final class Listing {
        final List<ModelInfo> models;
        final String error;
        final long at;

        Listing(List<ModelInfo> models, String error, long at) { this.models = models; this.error = error; this.at = at; }
    }

    private static final class Choice {
        final Transport transport;
        final long at;

        Choice(Transport transport, long at) { this.transport = transport; this.at = at; }
    }

    private final List<Transport> transports;
    private final Fallback fallback;
    private final Map<String, String> requiredVersions;
    private final LongSupplier clock;
    private final long listTtlMs, failTtlMs, chosenTtlMs;
    private final ConcurrentHashMap<String, Choice> chosen = new ConcurrentHashMap<>();
    private final ConcurrentHashMap<Transport, Listing> listings = new ConcurrentHashMap<>();
    private final AtomicLong generation = new AtomicLong();
    private final DirectPath direct;
    private final PathChooser chooser = new PathChooser();

    /** The latency statistics behind the direct / relay choice (read-only use: status screens, tests). */
    PathChooser chooser() { return chooser; }

    Router(List<Transport> transports, Fallback fallback, Map<String, String> requiredVersions, LongSupplier clock, long listTtlMs,
           long failTtlMs, long chosenTtlMs) {
        this(transports, null, fallback, requiredVersions, clock, listTtlMs, failTtlMs, chosenTtlMs);
    }

    Router(List<Transport> transports, DirectPath direct, Fallback fallback, Map<String, String> requiredVersions, LongSupplier clock,
           long listTtlMs, long failTtlMs, long chosenTtlMs) {
        this.direct = direct;
        this.transports = Collections.unmodifiableList(new ArrayList<>(transports));
        this.fallback = fallback;
        this.requiredVersions = Collections.unmodifiableMap(new LinkedHashMap<>(requiredVersions));
        this.clock = clock;
        this.listTtlMs = listTtlMs; this.failTtlMs = failTtlMs; this.chosenTtlMs = chosenTtlMs;
    }

    Result run(String modelId, Bitmap bitmap) throws IOException {
        if (modelId == null || modelId.isEmpty()) throw new IllegalArgumentException("modelId is required");
        long gen = generation.get();
        List<String> attempts = new ArrayList<>();
        Set<Transport> tried = new HashSet<>();
        PaymentRequiredException[] pay = new PaymentRequiredException[1];

        // 1. same-device IPC (cached, then any IPC gateway with the model installed)
        Choice c = chosen.get(modelId);
        if (c != null && c.transport.path() == Path.IPC) {
            Result r = tryCached(modelId, bitmap, c, tried, attempts, pay);
            if (r != null) return r.because("ipc: same device");
        }
        Result r = tryTransports(modelId, bitmap, gen, tried, attempts, true, pay);
        if (r != null) return r.because("ipc: same device");

        // 2. direct and relay, faster first (PathChooser)
        boolean relayUsable = false;
        for (Transport t : transports) if (t.path() != Path.IPC) relayUsable = true;
        PathChooser.Decision d = chooser.choose(modelId, direct != null, relayUsable, clock.getAsLong());
        if (d.directFirst) {
            r = runDirect(modelId, bitmap, attempts, pay);
            if (r != null) return r.because(d.reason);
            if (!attempts.isEmpty()) log(modelId + ": falling back to relay after " + attempts);
            r = runRelay(modelId, bitmap, gen, tried, attempts, pay);
            if (r != null) return r.because(direct == null ? d.reason : "relay: direct did not work");
        } else {
            r = runRelay(modelId, bitmap, gen, tried, attempts, pay);
            if (r != null) return r.because(d.reason);
            r = runDirect(modelId, bitmap, attempts, pay);
            if (r != null) return r.because("direct: relay did not work");
        }

        if (fallback == null) {
            attempts.add("fallback: none set");
            if (pay[0] != null) throw pay[0];               // the hub would run it, but not for this wallet / maxPrice
            throw new GatewayUnavailableException(modelId, attempts);
        }
        long t0 = clock.getAsLong();
        try {
            Result f = fallback.run(modelId, bitmap);
            if (f == null) throw new IOException("fallback returned null");
            return f.on(Path.FALLBACK, "fallback", clock.getAsLong() - t0)
                    .because(pay[0] != null ? "fallback: " + pay[0].code : "fallback: no gateway could run it");
        } catch (Exception e) {
            if (e instanceof IOException) rethrowInterrupt((IOException) e);
            attempts.add("fallback: " + reason(e));
            GatewayUnavailableException x = new GatewayUnavailableException(modelId, attempts);
            x.initCause(e);
            throw x;
        }
    }

    private Result runDirect(String modelId, Bitmap bitmap, List<String> attempts, PaymentRequiredException[] pay) throws IOException {
        if (direct == null) return null;
        long t0 = clock.getAsLong();
        Result d = direct.run(modelId, requiredVersions.get(modelId), bitmap, attempts, pay);
        if (d == null) return null;
        try {
            Result ok = accept(modelId, d);
            chooser.record(modelId, Path.DIRECT, clock.getAsLong() - t0, clock.getAsLong());
            return ok;
        } catch (GatewayException e) {
            attempts.add("direct " + d.gateway() + ": " + reason(e));
            return null;
        }
    }

    private Result runRelay(String modelId, Bitmap bitmap, long gen, Set<Transport> tried, List<String> attempts, PaymentRequiredException[] pay)
            throws IOException {
        long t0 = clock.getAsLong();
        Result r = null;
        Choice c = chosen.get(modelId);
        if (c != null && !tried.contains(c.transport)) r = tryCached(modelId, bitmap, c, tried, attempts, pay);
        if (r == null) r = tryTransports(modelId, bitmap, gen, tried, attempts, false, pay);
        if (r != null && r.path() == Path.RELAY) chooser.record(modelId, Path.RELAY, clock.getAsLong() - t0, clock.getAsLong());
        return r;
    }

    /** Why a nearer path was skipped, so app developers can see it (logcat tag {@code aigw-client}). Never throws. */
    static void log(String msg) {
        try { android.util.Log.i("aigw-client", msg); } catch (Throwable ignored) { /* JVM unit tests: android.util.Log is a stub */ }
    }

    private Result tryCached(String modelId, Bitmap bitmap, Choice c, Set<Transport> tried, List<String> attempts,
                             PaymentRequiredException[] pay) throws IOException {
        if (clock.getAsLong() - c.at >= chosenTtlMs) return null;
        tried.add(c.transport);
        try {
            return accept(modelId, c.transport.run(modelId, bitmap));
        } catch (IOException e) {
            rethrowInterrupt(e);
            if (e instanceof PaymentRequiredException) pay[0] = (PaymentRequiredException) e;
            attempts.add(c.transport.label() + ": " + reason(e));
            forget(modelId, c.transport);
            return null;
        }
    }

    /**
     * Pass 0 (installed on that gateway), then pass 1 (forwarded to its peer), over IPC transports only
     * ({@code ipcOnly}, pass 0 only) or over all transports not tried yet.
     */
    private Result tryTransports(String modelId, Bitmap bitmap, long gen, Set<Transport> tried, List<String> attempts, boolean ipcOnly,
                                 PaymentRequiredException[] pay) throws IOException {
        for (int pass = 0; pass < (ipcOnly ? 1 : 2); pass++) {
            for (Transport t : transports) {
                if (tried.contains(t) || (ipcOnly && t.path() != Path.IPC)) continue;
                String why = t.unavailableReason();
                if (why != null) { tried.add(t); attempts.add(t.label() + ": " + why); continue; }
                Listing l = listing(t, gen);
                if (l.error != null) { tried.add(t); attempts.add(t.label() + ": unreachable (" + l.error + ")"); continue; }
                ModelInfo m = find(l.models, modelId);
                if (m == null) { tried.add(t); attempts.add(t.label() + ": model not available"); continue; }
                if (pass == 0 && !m.isLocal()) continue;
                String req = requiredVersions.get(modelId);
                if (req != null && !req.equals(m.version)) {
                    tried.add(t);
                    attempts.add(t.label() + ": has version " + m.version + ", " + req + " required");
                    continue;
                }
                tried.add(t);
                try {
                    Result r = accept(modelId, t.run(modelId, bitmap));
                    if (generation.get() == gen) chosen.put(modelId, new Choice(t, clock.getAsLong()));
                    return r;
                } catch (IOException e) {
                    rethrowInterrupt(e);
                    if (e instanceof PaymentRequiredException) pay[0] = (PaymentRequiredException) e;
                    attempts.add(t.label() + ": " + reason(e));
                    listings.remove(t);
                }
            }
        }
        return null;
    }

    /**
     * Models of every reachable gateway, nearest first; a model offered by several appears once (installed copies
     * win over forwarded ones). Throws when gateways are configured but none answered.
     */
    List<ModelInfo> models() throws IOException {
        long gen = generation.get();
        Map<String, ModelInfo> out = new LinkedHashMap<>();
        List<ModelInfo> forwarded = new ArrayList<>();
        List<String> attempts = new ArrayList<>();
        boolean answered = false;
        for (Transport t : transports) {
            String why = t.unavailableReason();
            if (why != null) { attempts.add(t.label() + ": " + why); continue; }
            Listing l = listing(t, gen);
            if (l.error != null) { attempts.add(t.label() + ": unreachable (" + l.error + ")"); continue; }
            answered = true;
            for (ModelInfo m : l.models) {
                if (m.isLocal()) out.putIfAbsent(m.id, m);
                else forwarded.add(m);
            }
        }
        for (ModelInfo m : forwarded) out.putIfAbsent(m.id, m);
        if (!answered && !transports.isEmpty()) throw new GatewayUnavailableException("*", attempts);
        return Collections.unmodifiableList(new ArrayList<>(out.values()));
    }

    /** Forgets every cached path and listing (call on network changes). */
    void invalidateAll() {
        generation.incrementAndGet();
        chosen.clear();
        listings.clear();
        if (direct != null) direct.invalidate();
        chooser.clear();
    }

    /** Path currently cached for {@code modelId}, or null. */
    Path cachedPath(String modelId) {
        Choice c = chosen.get(modelId);
        return c == null ? null : c.transport.path();
    }

    /** Label of the transport cached for {@code modelId}, or null. */
    String cachedLabel(String modelId) {
        Choice c = chosen.get(modelId);
        return c == null ? null : c.transport.label();
    }

    void close() { for (Transport t : transports) t.close(); }

    private Listing listing(Transport t, long gen) {
        long now = clock.getAsLong();
        Listing l = listings.get(t);
        if (l != null && now - l.at < (l.error == null ? listTtlMs : failTtlMs)) return l;
        try {
            l = new Listing(t.models(), null, now);
        } catch (IOException e) {
            l = new Listing(null, reason(e), now);
        }
        if (generation.get() == gen) listings.put(t, l);
        return l;
    }

    private Result accept(String modelId, Result r) throws GatewayException {
        if (r == null) throw new GatewayException("protocol", 0, "no result");
        String req = requiredVersions.get(modelId);
        if (req != null && !req.equals(r.modelVersion()))
            throw new GatewayException("version_mismatch", 0, "served version " + r.modelVersion() + ", " + req + " required");
        return r;
    }

    private void forget(String modelId, Transport t) {
        Choice c = chosen.get(modelId);
        if (c != null && c.transport == t) chosen.remove(modelId, c);
        listings.remove(t);
    }

    private static ModelInfo find(List<ModelInfo> models, String id) {
        for (ModelInfo m : models) if (id.equals(m.id)) return m;
        return null;
    }

    /** A thread interrupt must stop the whole call, not move on to the next path (socket timeouts do move on). */
    private static void rethrowInterrupt(IOException e) throws IOException {
        if (e instanceof InterruptedIOException && !(e instanceof SocketTimeoutException)) throw e;
    }

    private static String reason(Exception e) {
        String m = e.getMessage();
        return m == null || m.isEmpty() ? e.getClass().getSimpleName() : m;
    }
}
