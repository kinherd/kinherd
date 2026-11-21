// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.client;

/** How a request reached a model, nearest first. {@link #wire()} is the lower-case name used in logs and docs. */
public enum Path {
    /** Same-device gateway app over Binder IPC (raw pixels, no network). */
    IPC("ipc"),
    /**
     * Straight to a model node on the same LAN, with a single-use ticket from the hub ({@code POST /v1/route}) and
     * TLS pinned to the node certificate the hub reported (JPEG body).
     */
    DIRECT("direct"),
    /** Through the hub over HTTPS (JPEG body); the hub runs the model or relays it to a node. */
    RELAY("relay"),
    /** The app's own {@link Fallback} (for example an on-device model inside the app). */
    FALLBACK("fallback");

    private final String wire;

    Path(String wire) { this.wire = wire; }

    /** {@code "ipc"}, {@code "direct"}, {@code "relay"} or {@code "fallback"}. */
    public String wire() { return wire; }
}
