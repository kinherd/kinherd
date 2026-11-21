// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.config;

/** gateway.conf is unusable (the message says what to fix); the service shows it as status and does not serve. */
public final class ConfigException extends Exception {
    public ConfigException(String message) { super(message); }
}
