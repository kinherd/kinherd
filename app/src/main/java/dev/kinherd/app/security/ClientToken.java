// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.security;

import java.util.Collections;
import java.util.Set;

/**
 * An authenticated client: its name, the models it may use ({@code "*"} = all) and its own rate limit. Two role flags
 * (gateway.conf {@code "hub": true} / {@code "node": true}): on a model node, only hub tokens are accepted; on a hub,
 * node tokens may only register their node ({@code POST /v1/nodes/register}).
 */
public final class ClientToken {
    public static final String ALL_MODELS = "*";

    public final String client;
    private final Set<String> models;
    /** Requests per minute for this token. */
    public final int ratePerMinute;

    /** The hub calling this node (node mode). */
    public final boolean hub;
    /** A model node registering with this hub (hub mode). */
    public final boolean node;

    public ClientToken(String client, Set<String> models, int ratePerMinute) { this(client, models, ratePerMinute, false, false); }

    /** When the token stops working (epoch ms; gateway.conf {@code "expiresAt"}), 0 = no expiry of its own. */
    public final long expiresAtMs;

    public ClientToken(String client, Set<String> models, int ratePerMinute, boolean hub, boolean node) {
        this(client, models, ratePerMinute, hub, node, 0);
    }

    public ClientToken(String client, Set<String> models, int ratePerMinute, boolean hub, boolean node, long expiresAtMs) {
        this.expiresAtMs = expiresAtMs;
        this.client = client;
        this.models = Collections.unmodifiableSet(models);
        this.ratePerMinute = ratePerMinute;
        this.hub = hub;
        this.node = node;
    }

    public boolean allows(String modelId) { return models.contains(ALL_MODELS) || models.contains(modelId); }

    public Set<String> models() { return models; }
}
