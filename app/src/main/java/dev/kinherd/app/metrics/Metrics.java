// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.metrics;

import java.util.Map;
import java.util.TreeMap;

/**
 * In-memory request counters and per-model latency histograms. Thread-safe; values reset when the service restarts
 * (Prometheus handles counter resets). Gauges (queue depth, loaded models, memory) are read from the scheduler at
 * scrape time by {@link PrometheusFormat}.
 */
public final class Metrics {
    /** Histogram upper bounds in seconds (inference on a phone GPU is 0.01–5 s; CPU fallback can take tens of s). */
    public static final double[] BUCKETS = {0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60};
    /** Label used for requests that do not target a model (/health, /v1/models, errors before routing). */
    public static final String NO_MODEL = "none";

    /** Latency histogram for one model. */
    public static final class Histogram {
        public final long[] counts = new long[BUCKETS.length]; // non-cumulative per bucket
        public long count;
        public double sum;

        Histogram copy() {
            Histogram h = new Histogram();
            System.arraycopy(counts, 0, h.counts, 0, counts.length);
            h.count = count; h.sum = sum;
            return h;
        }
    }

    /** Immutable copy for rendering. Keys are sorted for stable output. */
    public static final class Snapshot {
        /** model → (status → count). */
        public final Map<String, Map<Integer, Long>> requests;
        public final Map<String, Histogram> durations;

        /** "peer\u0000model" → (status → count) for requests forwarded to a peer. */
        public final Map<String, Map<Integer, Long>> forwarded;
        /** "peer\u0000model" → total seconds of forwarded requests (all statuses). */
        public final Map<String, Double> forwardedSeconds;

        Snapshot(Map<String, Map<Integer, Long>> requests, Map<String, Histogram> durations, Map<String, Map<Integer, Long>> forwarded,
                 Map<String, Double> forwardedSeconds) {
            this.requests = requests; this.durations = durations; this.forwarded = forwarded; this.forwardedSeconds = forwardedSeconds;
        }
    }

    private final Map<String, Map<Integer, Long>> forwarded = new TreeMap<>();
    private final Map<String, Double> forwardedSeconds = new TreeMap<>();

    /** Records one request forwarded to {@code peer} (any status, including transport failures as 502/504). */
    public synchronized void forwarded(String peer, String model, int status, double seconds) {
        String k = peer + "\u0000" + model;
        forwarded.computeIfAbsent(k, x -> new TreeMap<>()).merge(status, 1L, Long::sum);
        forwardedSeconds.merge(k, seconds, Double::sum);
    }

    private final Map<String, Map<Integer, Long>> requests = new TreeMap<>();
    private final Map<String, Histogram> durations = new TreeMap<>();

    public synchronized void request(String model, int status) {
        requests.computeIfAbsent(model == null ? NO_MODEL : model, k -> new TreeMap<>()).merge(status, 1L, Long::sum);
    }

    /** Records one completed inference request's wall time. */
    public synchronized void duration(String model, double seconds) {
        Histogram h = durations.computeIfAbsent(model, k -> new Histogram());
        h.count++;
        h.sum += seconds;
        for (int i = 0; i < BUCKETS.length; i++) if (seconds <= BUCKETS[i]) { h.counts[i]++; break; }
    }

    public synchronized Snapshot snapshot() {
        Map<String, Map<Integer, Long>> r = new TreeMap<>();
        for (Map.Entry<String, Map<Integer, Long>> e : requests.entrySet()) r.put(e.getKey(), new TreeMap<>(e.getValue()));
        Map<String, Histogram> d = new TreeMap<>();
        for (Map.Entry<String, Histogram> e : durations.entrySet()) d.put(e.getKey(), e.getValue().copy());
        Map<String, Map<Integer, Long>> f = new TreeMap<>();
        for (Map.Entry<String, Map<Integer, Long>> e : forwarded.entrySet()) f.put(e.getKey(), new TreeMap<>(e.getValue()));
        return new Snapshot(r, d, f, new TreeMap<>(forwardedSeconds));
    }

    /** Total requests for one model across statuses. */
    public synchronized long requestsFor(String model) {
        Map<Integer, Long> m = requests.get(model);
        long n = 0;
        if (m != null) for (long v : m.values()) n += v;
        return n;
    }
}
