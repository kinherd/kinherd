// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.sched;

/** Millisecond clock, injectable so time-based behaviour (idle unload, rate limits, tickets) is unit-testable. */
public interface Clock {
    long nowMs();

    /** Monotonic (since boot, arbitrary origin): for intervals and timeouts only, never for absolute timestamps. */
    Clock SYSTEM = () -> System.nanoTime() / 1_000_000L;

    /** Wall clock (Unix epoch ms): for anything compared with or sent to other machines (tickets, usage reports). */
    Clock WALL = System::currentTimeMillis;
}
