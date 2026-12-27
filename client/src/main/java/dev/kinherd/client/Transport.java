// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.client;

import android.graphics.Bitmap;

import java.io.IOException;
import java.util.List;

/** One way of reaching a gateway. The selection logic ({@link Router}) only sees this interface, so it is JVM-testable. */
interface Transport {
    Path path();

    /** {@code "ipc"} or the gateway's base URL; used in results and error messages. */
    String label();

    /** Null when this transport can be tried at all, else why not (e.g. "gateway app not installed"). No I/O. */
    String unavailableReason();

    /** {@code GET /v1/models}. */
    List<ModelInfo> models() throws IOException;

    /** {@code POST /v1/models/{id}/run}. */
    Result run(String modelId, Bitmap bitmap) throws IOException;

    /**
     * {@code POST /v1/models/{id}/run} as part of the logical request {@code requestId} ({@code X-Request-ID}): every
     * attempt of one {@link Router#run} call carries the same id, so a hub that already ran it answers 409
     * {@code duplicate_request} instead of running and charging it again. Transports without request ids ignore it.
     */
    default Result run(String modelId, Bitmap bitmap, String requestId) throws IOException { return run(modelId, bitmap); }

    /** The longest one {@link #run} can take before it gives up (connect plus read timeout); 0 when not bounded here. */
    default long maxAttemptMs() { return 0; }

    /** Releases bindings / connections. */
    void close();
}
