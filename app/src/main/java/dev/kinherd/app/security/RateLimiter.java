// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.security;

import dev.kinherd.app.sched.Clock;

import java.util.ArrayDeque;
import java.util.HashMap;
import java.util.Map;

/** Sliding one-minute window per key (client). Thread-safe. */
public final class RateLimiter {
    static final long WINDOW_MS = 60_000;
    private final Clock clock;
    private final Map<String, ArrayDeque<Long>> hits = new HashMap<>();

    public RateLimiter(Clock clock) { this.clock = clock; }

    /** Records a hit and returns true if {@code key} has made fewer than {@code perMinute} requests in the last minute. */
    public synchronized boolean tryAcquire(String key, int perMinute) {
        long now = clock.nowMs();
        ArrayDeque<Long> q = hits.computeIfAbsent(key, k -> new ArrayDeque<>());
        while (!q.isEmpty() && now - q.peekFirst() >= WINDOW_MS) q.pollFirst();
        if (q.size() >= perMinute) return false;
        q.addLast(now);
        return true;
    }

    /** Seconds until {@code key} may send again (for Retry-After); 0 if it may now. */
    public synchronized int retryAfterSeconds(String key, int perMinute) {
        ArrayDeque<Long> q = hits.get(key);
        if (q == null || q.size() < perMinute) return 0;
        long wait = WINDOW_MS - (clock.nowMs() - q.peekFirst());
        return (int) Math.max(1, (wait + 999) / 1000);
    }
}
