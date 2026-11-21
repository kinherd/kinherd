// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.runtime;

import android.graphics.Bitmap;

/**
 * Executes one model on one accelerator. Lifecycle: {@link #load()} once, {@link #run(Bitmap)} many times, then
 * {@link #unload()}. Implementations are not thread-safe: the scheduler calls a runner from a single worker thread.
 */
public interface ModelRunner {

    /** Allocates native resources; throws if this accelerator cannot run the model (the selector then tries the next). */
    void load() throws Exception;

    /** Runs the model on one decoded image. The caller owns (and recycles) the bitmap. */
    RunResult run(Bitmap image) throws Exception;

    /**
     * Same as {@link #run(Bitmap)}, recording render / pack / invoke / postprocess into {@code t}. Runners that do not
     * break their work down record it all as {@link Timings#INVOKE}.
     */
    default RunResult run(Bitmap image, Timings t) throws Exception {
        long t0 = Timings.now();
        RunResult r = run(image);
        t.since(Timings.INVOKE, t0);
        return r;
    }

    /** Frees native resources. Safe to call more than once, and after a failed load. */
    void unload();

    /** Short backend label for status and responses, e.g. {@code "litert-gpu"} or {@code "interpreter-xnnpack"}. */
    String backend();
}
