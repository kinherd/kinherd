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

    /** Releases bindings / connections. */
    void close();
}
