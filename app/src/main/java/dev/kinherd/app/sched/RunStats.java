// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.sched;

import java.util.Arrays;
import java.util.List;

/**
 * Point-in-time run statistics of one model slot: the last {@link ModelScheduler#RECENT_RUNS} runner times on its
 * current backend (time inside the runner: render, pack, invoke, postprocess; no queueing or load), how often it
 * loaded, and the accelerators skipped on the last load. Used for node benchmarks.
 */
public final class RunStats {
    public final String id, version, backend, error;
    public final ModelStatus.State state;
    public final long loads;
    public final List<String> skipped;
    private final double[] samples;

    public RunStats(String id, String version, ModelStatus.State state, String backend, String error, long loads,
                    List<String> skipped, double[] samples) {
        this.id = id; this.version = version; this.state = state; this.backend = backend; this.error = error; this.loads = loads;
        this.skipped = skipped == null ? List.of() : List.copyOf(skipped);
        this.samples = samples.clone();
    }

    public int count() { return samples.length; }

    /** Nearest-rank percentile ({@code p} in 0..100) of the samples, rounded to 0.1 ms; NaN without samples. */
    public double percentile(double p) {
        if (samples.length == 0) return Double.NaN;
        double[] s = samples.clone();
        Arrays.sort(s);
        int rank = (int) Math.ceil(p / 100.0 * s.length);
        double v = s[Math.max(0, Math.min(s.length - 1, rank - 1))];
        return Math.round(v * 10) / 10.0;
    }
}
