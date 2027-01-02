// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.pair;

/**
 * Where the node token from pairing and the hub pin are kept. On the device: {@code KeystoreTokenVault} (AES-GCM
 * under a key in the Android Keystore, in app-private storage, so neither the token nor the pin sits in
 * gateway.conf on adb-writable external storage). Tests: {@link Memory}.
 */
public interface TokenVault {
    /** The stored token, or null. */
    String get();

    /** The hub this node is paired with ({@link HubPin#toJson}), or null when not paired. */
    String pin();

    /** Stores both in one step: after a stop or a failure there is neither or both. */
    void put(String token, String pinJson);

    /** Forgets token and pin (local "Reset pairing"). */
    void clear();

    /** In-memory vault for tests. */
    final class Memory implements TokenVault {
        private volatile String token, pin;
        @Override public String get() { return token; }
        @Override public String pin() { return pin; }
        @Override public void put(String t, String p) { token = t; pin = p; }
        @Override public void clear() { token = null; pin = null; }
    }
}
