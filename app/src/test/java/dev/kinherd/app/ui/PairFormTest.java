// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertSame;
import static org.junit.Assert.assertTrue;

import dev.kinherd.app.pair.DiscoveredHub;

import org.junit.Test;

import java.util.List;
import java.util.Map;

/** The pairing screen: when "Find the hub" works, and what a rotation keeps. */
public class PairFormTest {
    private static final String FP = "3f2a91c07be4d1025a6e0b3c9d8f7a61e2b4c5d6f708192a3b4c5d6e7f809a1b";

    private static DiscoveredHub hub() {
        return DiscoveredHub.parse("home", 8443, List.of("fd00:0:0:0:0:0:0:20", "192.168.20.20"),
                Map.of("v", "1", "fp", FP, "name", "Home \"hub\"", "pub", "https://hub.example.com", "ver", "0.3.8"));
    }

    @Test public void findWorksOnlyWhenNothingRuns() {
        PairForm f = new PairForm();
        assertTrue(f.canFind());
        f.searching = true;
        assertFalse(f.canFind());
        f.busy = true; // the search goes on while a pairing starts
        f.searching = false;
        assertFalse(f.canFind());
        f.busy = false; // the pairing failed: search again
        assertTrue(f.canFind());
    }

    @Test public void aRotationKeepsTheConfirmedHubAndTheWaitingAction() {
        PairForm f = new PairForm();
        f.chosen = hub();
        f.waiting = PairForm.Action.DEVICE_CODE;
        f.busy = f.searching = true;
        PairForm g = PairForm.restore(f.save());
        assertEquals(FP, g.chosen.certSha256);
        assertEquals(f.chosen.pairUrl(), g.chosen.pairUrl());
        assertEquals(f.chosen.lanUrls(), g.chosen.lanUrls());
        assertEquals(f.chosen.name, g.chosen.name);
        assertEquals(f.chosen.publicUrl, g.chosen.publicUrl);
        assertEquals(f.chosen.version, g.chosen.version);
        assertTrue(g.canFind());
        assertEquals(PairForm.Action.DEVICE_CODE, g.takeWaiting());
        assertNull(g.takeWaiting()); // once
    }

    @Test public void theConfirmedHubCountsOnlyForItsAddress() {
        PairForm f = new PairForm();
        assertNull(f.hubAt(""));
        f.chosen = hub();
        assertSame(f.chosen, f.hubAt(f.chosen.pairUrl()));
        assertNull(f.hubAt("https://hub.example.com"));
    }

    @Test public void nothingSavedOrNotAHub() {
        assertNull(PairForm.restore(null).chosen);
        assertNull(PairForm.restore(new PairForm().save()).chosen);
        assertNull(PairForm.restore("{").chosen);
        PairForm f = new PairForm();
        f.chosen = hub();
        assertNull(PairForm.restore(f.save().replace(FP, "abc")).chosen); // checked again, as when it was found
        assertNull(PairForm.restore("{\"waiting\":\"OTHER\"}").waiting);
    }
}
