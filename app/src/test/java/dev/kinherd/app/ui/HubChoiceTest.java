// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertTrue;

import dev.kinherd.app.pair.DiscoveredHub;

import org.junit.Test;

import java.util.List;
import java.util.Map;

public class HubChoiceTest {
    @Test public void theFullFingerprintComesFirst() {
        String fp = "0123456789abcdef".repeat(4);
        DiscoveredHub h = DiscoveredHub.parse("home", 8443, List.of("192.168.1.2"), Map.of("v", "1", "fp", fp, "name", "Home"));
        String c = HubChoice.confirmation(h, "compare");
        String[] lines = c.split("\n");
        assertEquals("0123 4567 89AB CDEF", lines[0]);
        assertEquals("0123 4567 89AB CDEF", lines[3]);
        assertTrue(c.contains("Name: \"Home\""));
        assertTrue(HubChoice.item(h).startsWith(DiscoveredHub.fingerprint(fp) + "\n192.168.1.2\n"));
    }
}
