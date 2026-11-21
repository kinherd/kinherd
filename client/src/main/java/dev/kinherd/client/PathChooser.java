// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.client;

import java.util.Locale;
import java.util.concurrent.ConcurrentHashMap;

/**
 * Latency-aware choice between the direct and the relay path, per model: an EWMA of the client-measured end-to-end
 * time of successful runs on each path. The faster path is preferred, with {@link #HYSTERESIS} (the other path must be
 * at least 15 % faster to take over, so the choice does not flap), and the other path is re-probed every
 * {@link #PROBE_EVERY}th call or when its last sample is older than {@link #PROBE_MS}, so it can win back. Without
 * data, direct goes first (it is the nearer path). Thread-safe.
 */
final class PathChooser {
    static final double ALPHA = 0.3, HYSTERESIS = 1.15;
    static final int PROBE_EVERY = 20;
    static final long PROBE_MS = 120_000;

    static final class Decision {
        final boolean directFirst;
        final String reason;
        Decision(boolean directFirst, String reason) { this.directFirst = directFirst; this.reason = reason; }
    }

    private static final class Stats {
        Double direct, relay;
        long directAt, relayAt;
        boolean preferDirect = true;
        int calls;
    }

    private final ConcurrentHashMap<String, Stats> stats = new ConcurrentHashMap<>();

    Decision choose(String model, boolean directUsable, boolean relayUsable, long now) {
        if (!relayUsable) return new Decision(true, "direct: no relay configured");
        if (!directUsable) return new Decision(false, "relay: direct off");
        Stats s = stats.computeIfAbsent(model, k -> new Stats());
        synchronized (s) {
            int n = ++s.calls;
            if (s.direct == null) return new Decision(true, "direct: first try");
            if (s.relay == null) {
                if (n % PROBE_EVERY == 0) return new Decision(false, "relay: probe (no relay sample yet)");
                return new Decision(true, "direct: " + ms(s.direct) + " ms, relay not measured");
            }
            if (s.preferDirect && s.relay * HYSTERESIS < s.direct) s.preferDirect = false;
            else if (!s.preferDirect && s.direct * HYSTERESIS < s.relay) s.preferDirect = true;
            boolean pd = s.preferDirect;
            long otherAt = pd ? s.relayAt : s.directAt;
            if (n % PROBE_EVERY == 0 || now - otherAt >= PROBE_MS)
                return new Decision(!pd, (pd ? "relay" : "direct") + ": probe (" + ms(pd ? s.relay : s.direct) + " vs "
                        + ms(pd ? s.direct : s.relay) + " ms)");
            double mine = pd ? s.direct : s.relay, other = pd ? s.relay : s.direct;
            return new Decision(pd, (pd ? "direct" : "relay") + (mine <= other ? ": faster (" : ": kept, within 15% (") + ms(mine) + " vs " + ms(other) + " ms)");
        }
    }

    /** A successful run on {@code p} took {@code ms} end to end. */
    void record(String model, Path p, long ms, long now) {
        if (p != Path.DIRECT && p != Path.RELAY) return;
        Stats s = stats.computeIfAbsent(model, k -> new Stats());
        synchronized (s) {
            if (p == Path.DIRECT) { s.direct = s.direct == null ? ms : s.direct + ALPHA * (ms - s.direct); s.directAt = now; }
            else { s.relay = s.relay == null ? ms : s.relay + ALPHA * (ms - s.relay); s.relayAt = now; }
        }
    }

    /** EWMA ms of {@code p} for {@code model}, or null (status screens, tests). */
    Double ewma(String model, Path p) {
        Stats s = stats.get(model);
        if (s == null) return null;
        synchronized (s) { return p == Path.DIRECT ? s.direct : p == Path.RELAY ? s.relay : null; }
    }

    void clear() { stats.clear(); }

    private static String ms(double v) { return String.format(Locale.ROOT, "%.0f", v); }
}
