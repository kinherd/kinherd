// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.pair;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import org.junit.Test;

import java.util.Random;

/**
 * Random pair / re-pair / reset sequences through the pin steps NodePairing runs ({@link HubPin#checkRepoint}, then
 * {@link HubPin#pinAfter} on the hub's answer). Whatever the payloads and answers, until a local reset:
 * <ul>
 *   <li>a pinned certificate is never dropped or swapped (the stored pin keeps it, and the link check demands it);</li>
 *   <li>the link origin never changes, and the pair origin only moves between the pinned pair and link origins;</li>
 *   <li>a refused step leaves the stored pin as it was.</li>
 * </ul>
 */
public class HubPinRepairPropertyTest {
    private static final String[] HUBS = {"https://hub.example.com", "https://hub.example.com:8095", "https://10.0.0.2:8095",
            "https://other.example", "http://hub.example.com"};
    private static final String[] CERTS = {null, "aa".repeat(32), "bb".repeat(32)};
    private static final String[] WS = {"wss://hub.example.com/v1/nodes/connect", "wss://hub.example.com:8095/v1/nodes/connect",
            "wss://10.0.0.2:8095/v1/nodes/connect", "wss://other.example/v1/nodes/connect", "ws://hub.example.com/v1/nodes/connect"};

    @Test
    public void aPinIsNeverWeakenedWithoutALocalReset() {
        int pairs = 0, repairs = 0, refused = 0;
        for (long seed = 1; seed <= 300; seed++) {
            Random r = new Random(seed);
            String stored = null; // the vault's pin
            for (int step = 0; step < 60; step++) {
                if (r.nextInt(12) == 0) { stored = null; continue; } // Reset pairing
                String hub = HUBS[r.nextInt(HUBS.length)], cert = CERTS[r.nextInt(CERTS.length)], ws = WS[r.nextInt(WS.length)];
                boolean discovered = r.nextBoolean();
                HubPin before = HubPin.fromJson(stored);
                String next;
                try {
                    HubPin.checkRepoint(stored, hub, cert);
                    next = HubPin.pinAfter(stored, hub, cert, discovered, ws);
                } catch (HubPin.RepointException e) {
                    refused++;
                    continue; // nothing is saved
                }
                HubPin after = HubPin.fromJson(next);
                assertNotNull(after);
                String at = "seed " + seed + " step " + step + " (" + hub + ", " + cert + ", " + ws + ", discovered " + discovered + ")";
                if (before == null) {
                    pairs++;
                } else {
                    repairs++;
                    if (before.certSha256 != null) assertEquals(at + ": pinned certificate changed", before.certSha256, after.certSha256);
                    assertEquals(at + ": link origin moved", before.linkOrigin, after.linkOrigin);
                    assertTrue(at + ": pair origin moved to " + after.pairOrigin,
                            after.pairOrigin.equals(before.pairOrigin) || after.pairOrigin.equals(before.linkOrigin));
                    if (before.certSha256 != null) {
                        String pinnedCert = before.certSha256;
                        for (String c : CERTS) {
                            String nextPin = next;
                            boolean ok = pinnedCert.equals(c);
                            try {
                                HubPin.checkLink(nextPin, after.linkOrigin, c);
                                if (!ok) fail(at + ": link accepted certificate " + c + " instead of the pinned one");
                            } catch (HubPin.RepointException e) {
                                if (ok) fail(at + ": link refused the pinned certificate: " + e.getMessage());
                            }
                        }
                    }
                }
                stored = next;
            }
        }
        assertTrue("pairs " + pairs, pairs > 300);
        assertTrue("re-pairs " + repairs, repairs > 300);
        assertTrue("refused " + refused, refused > 1000);
    }
}
