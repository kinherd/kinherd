// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.lifecycle;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

import org.junit.Test;

public class LifecycleTest {

    @Test public void wakeLockPolicy() {
        assertTrue(PowerPolicy.holdWakeLock(true, true, true, 0));    // keepAwake on battery
        assertFalse(PowerPolicy.holdWakeLock(false, true, true, 0));  // phone on battery
        assertTrue(PowerPolicy.holdWakeLock(false, true, true, 1));   // phone on AC
        assertTrue(PowerPolicy.holdWakeLock(false, true, false, 0));  // TV: no battery present
        assertTrue(PowerPolicy.holdWakeLock(false, false, false, 0)); // no battery broadcast at all
    }

    @Test public void prefersEthernetAndIgnoresPublicAddresses() {
        NetworkChoice c = new NetworkChoice();
        assertNull(c.best());
        c.transport("wifi", NetworkChoice.Transport.WIFI);
        c.address("wifi", "192.168.100.78");
        assertEquals("192.168.100.78", c.best());
        assertEquals("Wi-Fi", c.bestLabel());
        c.address("eth", "192.168.100.90"); // address may arrive before capabilities
        assertEquals("192.168.100.78", c.best());
        c.transport("eth", NetworkChoice.Transport.ETHERNET);
        assertEquals("192.168.100.90", c.best());
        assertEquals("Ethernet", c.bestLabel());
        c.lost("eth");
        assertEquals("192.168.100.78", c.best());
        c.address("wifi", "100.64.1.2"); // carrier-grade NAT / public: never served
        assertNull(c.best());
        c.address("wifi", null);
        assertNull(c.best());
        c.address("wifi", "10.0.0.5");
        c.transport("wifi", null);
        assertNull(c.best());
    }
}
