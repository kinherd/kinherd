// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

/** Copies the gateway's current facts into a {@link GatewayInput}. Called on the monitor's background thread. */
public interface StatusSource {
    GatewayInput collect();
}
