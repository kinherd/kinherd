// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

/**
 * Debug builds built with {@code -PuiPreview=true} only: a scripted tour of every screen with fake state, for
 * screenshots on paired devices without touching their real pairing (the implementation lives in src/debug).
 */
public interface PreviewScript {
    int steps();
    /** Milliseconds each step stays on screen. */
    long stepMs();
    GatewayInput input(int step);
    PairingProgress pairing(int step);
    /** Extra screen on top of the root: null, "pair", "model:&lt;id&gt;", "settings", "licences", "confirm", "trust", "reset". */
    String overlay(int step);
    /** Short name of the step (logged, for matching screenshots). */
    String label(int step);
    /** Fixed marketplace data for the tour (null: none). */
    default Market.State market() { return null; }
}
