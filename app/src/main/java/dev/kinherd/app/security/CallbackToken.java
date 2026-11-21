// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.security;

import java.security.MessageDigest;
import java.security.SecureRandom;
import java.util.Collections;

/**
 * The node side of self-registration: a random token made at start-up, never written to disk, and sent to the hub
 * only inside the pinned, node-token-authenticated {@code POST /v1/nodes/register}. The hub then calls this node with
 * it, so a node needs no hub token in its own config. It changes on every start; the next heartbeat (≤ 30 s) tells
 * the hub the new one.
 */
public final class CallbackToken {
    private final String value;
    private final byte[] digest;
    private final ClientToken client;

    private CallbackToken(String value, String hubName) {
        this.value = value;
        this.digest = TokenStore.sha256(value);
        this.client = new ClientToken(hubName, Collections.singleton(ClientToken.ALL_MODELS), 100_000, true, false);
    }

    /** 256 random bits as 64 hex characters; the hub is audited as {@code hubName}. */
    public static CallbackToken random(String hubName) {
        byte[] b = new byte[32];
        new SecureRandom().nextBytes(b);
        StringBuilder sb = new StringBuilder(64);
        for (byte x : b) sb.append(Character.forDigit((x >> 4) & 0xf, 16)).append(Character.forDigit(x & 0xf, 16));
        return new CallbackToken(sb.toString(), hubName);
    }

    /** For tests. */
    public static CallbackToken of(String value, String hubName) { return new CallbackToken(value, hubName); }

    /** Only for the register call. Never log it. */
    public String value() { return value; }

    /** The hub's identity if {@code authorization} is {@code "Bearer <this token>"}, else null (constant time). */
    public ClientToken authenticate(String authorization) {
        if (authorization == null || !authorization.regionMatches(true, 0, "Bearer ", 0, 7)) return null;
        return MessageDigest.isEqual(TokenStore.sha256(authorization.substring(7).trim()), digest) ? client : null;
    }

    @Override public String toString() { return "CallbackToken(…)"; }
}
