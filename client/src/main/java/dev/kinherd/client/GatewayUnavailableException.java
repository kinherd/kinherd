// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.client;

import java.io.IOException;
import java.util.Collections;
import java.util.List;

/** No path (same-device gateway, LAN gateway or fallback) could serve the request. {@link #attempts} says why for each. */
public class GatewayUnavailableException extends IOException {
    public final String modelId;
    /** One line per path tried or skipped, nearest first, e.g. {@code "ipc: gateway app not installed"}. */
    public final List<String> attempts;

    public GatewayUnavailableException(String modelId, List<String> attempts) {
        super("no path can run \"" + modelId + "\": " + (attempts.isEmpty() ? "no gateway configured" : String.join("; ", attempts)));
        this.modelId = modelId;
        this.attempts = Collections.unmodifiableList(attempts);
    }
}
