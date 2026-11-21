// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.node;

import java.util.function.DoubleSupplier;

/**
 * Reconnect delays: exponential from {@code baseMs} (attempt 0) doubling up to {@code maxMs}, with "equal jitter":
 * attempt n waits uniformly between half and all of {@code min(max, base·2ⁿ)}, never less than {@code baseMs}. So
 * 1 s, 1–2 s, 2–4 s, … 30–60 s, and many nodes restarting together (a hub restart) do not reconnect in lock-step.
 */
public final class Backoff {
    public static final long BASE_MS = 1_000, MAX_MS = 60_000;

    private final long baseMs, maxMs;
    private final DoubleSupplier random;

    /** @param random uniform in [0, 1), e.g. {@code Math::random}; injectable for tests */
    public Backoff(long baseMs, long maxMs, DoubleSupplier random) {
        if (baseMs <= 0 || maxMs < baseMs) throw new IllegalArgumentException("need 0 < base <= max");
        this.baseMs = baseMs; this.maxMs = maxMs; this.random = random;
    }

    public static Backoff standard() { return new Backoff(BASE_MS, MAX_MS, Math::random); }

    /** Upper bound of the delay before reconnect attempt {@code attempt} (0-based). */
    public long capMs(int attempt) {
        int n = Math.max(0, Math.min(attempt, 30));
        long cap = baseMs << n;
        return cap <= 0 || cap > maxMs ? maxMs : cap;
    }

    public long delayMs(int attempt) {
        long cap = capMs(attempt);
        double r = Math.max(0, Math.min(1, random.getAsDouble()));
        long d = cap / 2 + (long) (r * (cap - cap / 2));
        return Math.max(baseMs, Math.min(cap, d));
    }

    /** Smallest attempt number whose cap is the maximum (used after the hub rejects the token: retry slowly). */
    public int maxAttempt() {
        int n = 0;
        while (capMs(n) < maxMs) n++;
        return n;
    }
}
