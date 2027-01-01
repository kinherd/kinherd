// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.node;

import dev.kinherd.app.sched.ModelStatus;
import dev.kinherd.app.sched.RunStats;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.util.HashMap;
import java.util.List;
import java.util.Map;

/**
 * Decides which per-model benchmark results to send the hub. From the scheduler's recent run timings
 * ({@link RunStats}): a model that loaded and has at least {@link #MIN_SAMPLES} runs on its backend reports p50/p95,
 * status {@code works} (first-preference accelerator) or {@code tweaks} (it fell back; notes say why); a model whose
 * load failed reports {@code fails} with the error in notes. Each model is reported at most every {@link #INTERVAL_MS}
 * (6 h), except right after it changes from {@code fails} to working, after each {@link #welcomed welcome}, and except on
 * demand (hub request), where any model with one sample or a failure is reported. Thread-safe.
 */
public final class BenchmarkTracker {
    public static final long INTERVAL_MS = 6 * 60 * 60_000L;
    public static final int MIN_SAMPLES = 5;

    private final Map<String, Long> lastSent = new HashMap<>();
    private final Map<String, String> lastStatus = new HashMap<>();

    /** A new connection: everything is due again, as the one before may have been dead already when results were sent. */
    public synchronized void welcomed() { lastSent.clear(); }

    /** Results due now (possibly empty); marks them sent. */
    public synchronized JSONArray due(List<RunStats> stats, long nowMs, boolean onDemand) {
        JSONArray out = new JSONArray();
        for (RunStats s : stats) {
            JSONObject r = result(s, onDemand ? 1 : MIN_SAMPLES);
            if (r == null) continue;
            String status = r.optString("status");
            Long last = lastSent.get(s.id);
            boolean recovered = "fails".equals(lastStatus.get(s.id)) && !"fails".equals(status);
            if (!onDemand && last != null && nowMs - last < INTERVAL_MS && !recovered) continue;
            lastSent.put(s.id, nowMs);
            lastStatus.put(s.id, status);
            out.put(r);
        }
        return out;
    }

    /** One result for {@code s}, or null when there is nothing to report yet. */
    static JSONObject result(RunStats s, int minSamples) {
        try {
            JSONObject r = new JSONObject().put("model", s.id).put("version", s.version);
            if (s.state == ModelStatus.State.ERROR) {
                return r.put("backend", s.backend == null ? JSONObject.NULL : s.backend).put("status", "fails")
                        .put("p50ms", JSONObject.NULL).put("p95ms", JSONObject.NULL)
                        .put("notes", s.error == null ? "load failed" : s.error);
            }
            if (s.count() < minSamples || s.backend == null) return null;
            return r.put("backend", s.backend).put("status", s.skipped.isEmpty() ? "works" : "tweaks")
                    .put("p50ms", s.percentile(50)).put("p95ms", s.percentile(95))
                    .put("notes", s.skipped.isEmpty() ? "" : "fell back, skipped " + String.join("; ", s.skipped))
                    .put("samples", s.count());
        } catch (JSONException e) { throw new IllegalStateException(e); }
    }
}
