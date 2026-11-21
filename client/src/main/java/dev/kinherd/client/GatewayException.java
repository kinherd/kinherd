// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.client;

import java.io.IOException;

/** A gateway answered with an error ({@code {"error":{"code","message"}}}), or its answer could not be used. */
public class GatewayException extends IOException {
    /** API error code such as {@code busy}, {@code model_not_found}, {@code unauthorized}; {@code "protocol"} for bad answers. */
    public final String code;
    /** HTTP status, or 0 for IPC and protocol errors. */
    public final int status;

    public GatewayException(String code, int status, String message) {
        super(code + (status > 0 ? " (" + status + ")" : "") + ": " + message);
        this.code = code;
        this.status = status;
    }
}
