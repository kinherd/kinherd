// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.runtime;

import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.Locale;
import java.util.Map;

/**
 * Per-request time breakdown in milliseconds (0.1 ms resolution), filled in as the request moves through the API
 * (decode), the scheduler (queue wait, model load) and the runner (render, pack, invoke, readout, postprocess). Phases
 * that run once per view (CLIP two-view) are summed. {@code readout} is the copy of the output tensor back to Java: on an
 * accelerator that runs asynchronously (LiteRT's GPU) {@code invoke} only queues the work and the wait for the result
 * lands here. Returned as {@code "timings"} on run responses.
 *
 * <p>Thread-safety: written by one thread at a time (the HTTP thread, then the model worker); the scheduler's
 * {@code Future} hand-off gives the needed happens-before edge, and every method is synchronized for good measure.
 */
public final class Timings {
    public static final String DECODE = "decode", QUEUE = "queue", LOAD = "load", RENDER = "render", PACK = "pack",
            INVOKE = "invoke", READOUT = "readout", POSTPROCESS = "postprocess",
            TOTAL = "total";

    private final Map<String, Long> nanos = new LinkedHashMap<>();

    /** Current {@link System#nanoTime()}, for {@link #since}. */
    public static long now() { return System.nanoTime(); }

    /** Adds the time since {@code startNanos} to {@code phase}; returns now, so calls can be chained phase to phase. */
    public synchronized long since(String phase, long startNanos) {
        long n = System.nanoTime();
        add(phase, n - startNanos);
        return n;
    }

    public synchronized void add(String phase, long durationNanos) {
        nanos.merge(phase, Math.max(0, durationNanos), Long::sum);
    }

    /** Milliseconds per phase, in the order the phases were first recorded. */
    public synchronized Map<String, Double> ms() {
        Map<String, Double> m = new LinkedHashMap<>();
        for (Map.Entry<String, Long> e : nanos.entrySet()) m.put(e.getKey(), Math.round(e.getValue() / 100_000.0) / 10.0);
        return Collections.unmodifiableMap(m);
    }

    /** One-line form for logs, e.g. {@code decode=12.3 queue=0.1 render=4.0 …}. */
    @Override public synchronized String toString() {
        StringBuilder b = new StringBuilder();
        for (Map.Entry<String, Double> e : ms().entrySet())
            b.append(b.length() == 0 ? "" : " ").append(e.getKey()).append('=').append(String.format(Locale.ROOT, "%.1f", e.getValue()));
        return b.toString();
    }
}
