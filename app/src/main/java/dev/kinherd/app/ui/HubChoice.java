// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import dev.kinherd.app.pair.DiscoveredHub;

/**
 * Texts for picking a discovered hub (plain text only: names from the network are never rendered as HTML). The full
 * fingerprint comes first and prominently, then the addresses, then the (sanitised, {@link DiscoveredHub#safeName})
 * name, so a name cannot pass itself off as the fingerprint line.
 */
final class HubChoice {
    private HubChoice() {}

    /** The fingerprint as four lines of four groups. */
    static String fingerprintBlock(String sha) {
        String[] g = DiscoveredHub.fingerprint(sha).split("-");
        if (g.length != 16) return DiscoveredHub.fingerprint(sha);
        StringBuilder b = new StringBuilder();
        for (int i = 0; i < 16; i++) b.append(i == 0 ? "" : i % 4 == 0 ? "\n" : " ").append(g[i]);
        return b.toString();
    }

    static String item(DiscoveredHub h) {
        return DiscoveredHub.fingerprint(h.certSha256) + "\n" + String.join(", ", h.addrs) + "\n\"" + h.name + "\"";
    }

    static String confirmation(DiscoveredHub h, String body) {
        String s = fingerprintBlock(h.certSha256) + "\n\n" + body + "\n\nAddress: " + h.pairUrl() + "\nName: \"" + h.name + "\"";
        if (!h.publicUrl.isEmpty()) s += "\nPublic URL (as announced): " + h.publicUrl;
        return s;
    }
}
