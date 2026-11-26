// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.api;

import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.Map;

/** Transport-independent HTTP response. */
public final class ApiResponse {
    public final int status;
    public final String contentType, body;
    private final Map<String, String> headers = new LinkedHashMap<>();

    public ApiResponse(int status, String contentType, String body) {
        this.status = status; this.contentType = contentType; this.body = body;
    }

    public static ApiResponse json(int status, String body) { return new ApiResponse(status, "application/json", body); }

    public ApiResponse header(String name, String value) { headers.put(name, value); return this; }

    public Map<String, String> headers() { return Collections.unmodifiableMap(headers); }

    private org.json.JSONObject usage;

    /** Token usage of a chat job ({@code input_tokens} / {@code output_tokens}), for the hub's result frame. */
    public ApiResponse usage(org.json.JSONObject u) { usage = u; return this; }

    public org.json.JSONObject usage() { return usage; }
}
