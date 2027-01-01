// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.client;

import java.io.IOException;
import java.util.Collections;
import java.util.List;

/**
 * No path (same-device gateway, LAN gateway or fallback) could serve the request. {@link #attempts} says why for each;
 * {@link #code()} and {@link #status()} are those of the last gateway that answered with an error. The cause is the
 * {@link OutcomeUnknownException} when a run may have happened, else the fallback's own error when it failed, else that
 * gateway's {@link GatewayException}.
 */
public class GatewayUnavailableException extends IOException {
    public final String modelId;
    /** One line per path tried or skipped, nearest first, e.g. {@code "ipc: gateway app not installed"}. */
    public final List<String> attempts;
    private final String code;
    private final int status;

    public GatewayUnavailableException(String modelId, List<String> attempts) {
        this(modelId, attempts, null, null);
    }

    GatewayUnavailableException(String modelId, List<String> attempts, GatewayException refusal, Throwable cause) {
        super(message(modelId, attempts), cause);
        this.modelId = modelId;
        this.attempts = Collections.unmodifiableList(attempts);
        this.code = refusal == null ? null : refusal.code;
        this.status = refusal == null ? 0 : refusal.status;
    }

    /** The gateway's error code, such as {@code unauthorized} or {@code not_local}; null when none answered with an error. */
    public String code() { return code; }

    /** The HTTP status of that answer; 0 without one. */
    public int status() { return status; }

    private static String message(String modelId, List<String> attempts) {
        return "no path can run \"" + modelId + "\": " + (attempts.isEmpty() ? "no gateway configured" : String.join("; ", attempts));
    }
}
