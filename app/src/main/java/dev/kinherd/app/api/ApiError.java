// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.api;

import org.json.JSONException;
import org.json.JSONObject;

/**
 * The single error schema of the API: {@code {"error":{"code":"<machine code>","message":"<human text>"}}} with a
 * matching HTTP status. Codes are stable; messages may change.
 */
public enum ApiError {
    BAD_REQUEST(400, "bad_request"),
    UNAUTHORIZED(401, "unauthorized"),
    /** Direct listener: missing, malformed, unverifiable, expired, reused or mismatched ticket (docs/DIRECT.md). */
    INVALID_TICKET(401, "invalid_ticket"),
    /** Direct listener, priced ticket: missing, malformed, out-of-order or wrong X-Use-Receipt (no use consumed). */
    INVALID_RECEIPT(401, "invalid_receipt"),
    FORBIDDEN(403, "forbidden"),
    MODEL_FORBIDDEN(403, "model_forbidden"),
    NOT_FOUND(404, "not_found"),
    MODEL_NOT_FOUND(404, "model_not_found"),
    METHOD_NOT_ALLOWED(405, "method_not_allowed"),
    CONFLICT(409, "conflict"),
    LENGTH_REQUIRED(411, "length_required"),
    PAYLOAD_TOO_LARGE(413, "payload_too_large"),
    UNSUPPORTED_MEDIA_TYPE(415, "unsupported_media_type"),
    RATE_LIMITED(429, "rate_limited"),
    BUSY(429, "busy"),
    INTERNAL(500, "internal"),
    INFERENCE_FAILED(500, "inference_failed"),
    PEER_UNAVAILABLE(502, "peer_unavailable"),
    UNAVAILABLE(503, "unavailable"),
    /** Direct listener: the replay cache is full of live tickets; retry shortly (or use the relay). */
    TOO_MANY_OUTSTANDING_TICKETS(503, "too_many_outstanding_tickets"),
    TIMEOUT(504, "timeout"),
    LOOP_DETECTED(508, "loop_detected");

    public final int status;
    public final String code;

    ApiError(int status, String code) { this.status = status; this.code = code; }

    /** JSON body for this error. */
    public String json(String message) {
        try {
            return new JSONObject().put("error", new JSONObject().put("code", code).put("message", message)).toString();
        } catch (JSONException e) { throw new IllegalStateException(e); }
    }

    /** Ready-to-send response. */
    public ApiResponse response(String message) { return ApiResponse.json(status, json(message)); }
}
