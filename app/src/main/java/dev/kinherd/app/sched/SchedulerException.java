// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.sched;

/** A request the scheduler cannot accept or complete; {@link #reason} maps to an HTTP status in the API layer. */
public final class SchedulerException extends Exception {
    public enum Reason {
        /** No such model id (404). */
        UNKNOWN_MODEL,
        /** The model's queue is full (429). */
        QUEUE_FULL,
        /** The model could not be loaded on any accelerator (503). */
        LOAD_FAILED,
        /** Loading would exceed the memory budget and nothing can be evicted right now (503). */
        OVER_BUDGET,
        /** The scheduler is shutting down (503). */
        SHUTDOWN
    }

    public final Reason reason;

    public SchedulerException(Reason reason, String message) {
        super(message);
        this.reason = reason;
    }
}
