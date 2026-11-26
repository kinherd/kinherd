// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.llm;

/** A chat engine error with the HTTP-style status and the node protocol's error code (docs/NODE_PROTOCOL.md). */
public final class LlamaException extends Exception {
    public final int status;
    public final String code;

    public LlamaException(int status, String code, String message) {
        super(message);
        this.status = status;
        this.code = code;
    }
}
