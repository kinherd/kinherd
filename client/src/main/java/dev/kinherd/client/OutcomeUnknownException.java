// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.client;

import java.io.IOException;
import java.io.InterruptedIOException;
import java.net.SocketTimeoutException;

/**
 * The request reached a gateway or node, but no usable answer came back (a read timeout, a dropped connection, an
 * unreadable 2xx answer, or 409 {@code duplicate_request}: that request id already ran or is still running). The run
 * may have happened and may have been charged, so the client never sends the same image to another remote path for
 * this call: {@link Router} goes to the app's {@link Fallback} (local) or gives up. The cause is the original error.
 */
public final class OutcomeUnknownException extends IOException {
    /** The gateway or node the request went to. */
    public final String where;

    OutcomeUnknownException(String where, IOException cause) {
        super(where + ": no answer after the request was sent, the outcome is unknown (" + reason(cause) + ")", cause);
        this.where = where;
    }

    /**
     * Classifies an error that happened after the whole request body was written: an error answer from the gateway
     * (HTTP status 300 or more, which is never charged) stays as it is, a thread interrupt stays as it is, anything
     * else becomes an {@link OutcomeUnknownException}.
     */
    static IOException afterSend(String where, IOException e) {
        if (e instanceof OutcomeUnknownException) return e;
        if (e instanceof InterruptedIOException && !(e instanceof SocketTimeoutException)) return e;
        if (e instanceof GatewayException) {
            GatewayException g = (GatewayException) e;
            boolean duplicate = g.status == 409 && "duplicate_request".equals(g.code);
            if (g.status >= 300 && !duplicate) return e;
        }
        return new OutcomeUnknownException(where, e);
    }

    private static String reason(Exception e) {
        String m = e.getMessage();
        return m == null || m.isEmpty() ? e.getClass().getSimpleName() : m;
    }
}
