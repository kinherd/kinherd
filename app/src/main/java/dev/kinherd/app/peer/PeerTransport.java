// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.peer;

import java.io.IOException;
import java.util.Map;

/** Sends one HTTP request to a peer gateway. Implemented over pinned HTTPS ({@link HttpsPeerTransport}) and by fakes in tests. */
public interface PeerTransport {
    /** A peer's answer. */
    final class Response {
        public final int status;
        public final String body;
        /** Retry-After header, or null. */
        public final String retryAfter;

        public Response(int status, String body, String retryAfter) { this.status = status; this.body = body; this.retryAfter = retryAfter; }
    }

    /**
     * @param headers extra request headers (the transport adds {@code Authorization: Bearer <peer token>})
     * @param body    request body for POST, or null for GET
     * @throws java.net.SocketTimeoutException when the peer does not answer in time
     * @throws IOException                     when it cannot be reached or its certificate does not match the pin
     */
    Response send(Peer peer, String method, String path, Map<String, String> headers, byte[] body, int timeoutMs) throws IOException;
}
