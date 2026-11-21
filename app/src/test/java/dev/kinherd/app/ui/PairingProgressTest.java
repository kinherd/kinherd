// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertSame;
import static org.junit.Assert.assertTrue;

import org.junit.After;
import org.junit.Test;

import java.util.ArrayList;
import java.util.List;

public class PairingProgressTest {
    @After public void reset() { PairingProgress.publish(PairingProgress.IDLE); }

    @Test public void lifecycle() {
        PairingProgress p = PairingProgress.contacting("https://h", true);
        assertEquals(PairingProgress.Phase.REQUESTING_CODE, p.phase);
        assertTrue(p.inFlight());
        p = p.showingCode("K7TQ3MZA", "https://h/admin/pair", "https://h/admin/pair?code=K7TQ3MZA", 900_000, 5);
        assertEquals(PairingProgress.Phase.SHOWING_CODE, p.phase);
        assertEquals(10, p.polling(10).intervalSec);
        assertEquals("https://h", p.hub);
        PairingProgress done = p.paired("home-hub", true);
        assertEquals(PairingProgress.Phase.PAIRED_PENDING, done.phase);
        assertFalse(done.inFlight());
        assertTrue(done.deviceFlow);
        // polling outside SHOWING_CODE changes nothing
        assertSame(done, done.polling(3));
        assertEquals("denied", p.failed("denied").error);
    }

    @Test public void listenersHearChangesOnly() {
        List<PairingProgress.Phase> heard = new ArrayList<>();
        PairingProgress.Listener l = x -> heard.add(x.phase);
        PairingProgress.addListener(l);
        try {
            PairingProgress c = PairingProgress.contacting("https://h", false);
            PairingProgress.publish(c);
            PairingProgress.publish(PairingProgress.contacting("https://h", false)); // equal: no event
            PairingProgress.publish(c.failed("x"));
            assertEquals(List.of(PairingProgress.Phase.CONTACTING, PairingProgress.Phase.FAILED), heard);
            assertEquals(PairingProgress.Phase.FAILED, PairingProgress.current().phase);
        } finally {
            PairingProgress.removeListener(l);
        }
    }
}
