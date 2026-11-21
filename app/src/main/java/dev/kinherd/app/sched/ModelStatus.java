// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.sched;

import dev.kinherd.app.model.ModelManifest;

/** Point-in-time view of one model slot, for /v1/models, /metrics and the status screen. */
public final class ModelStatus {
    /** Lifecycle of a model slot. */
    public enum State {
        UNLOADED, LOADING, LOADED, ERROR;
        public String wire() { return name().toLowerCase(java.util.Locale.ROOT); }
    }

    public final ModelManifest manifest;
    public final State state;
    /** Winning backend while loaded (or the last one used), else null. */
    public final String backend;
    /** Last load error, else null. */
    public final String error;
    public final int queueDepth;
    public final long runs, failures;

    public ModelStatus(ModelManifest manifest, State state, String backend, String error, int queueDepth, long runs, long failures) {
        this.manifest = manifest; this.state = state; this.backend = backend; this.error = error;
        this.queueDepth = queueDepth; this.runs = runs; this.failures = failures;
    }
}
