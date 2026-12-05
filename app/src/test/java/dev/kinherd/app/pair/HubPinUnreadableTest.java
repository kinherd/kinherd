// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.pair;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import org.junit.Test;

/**
 * A stored hub pin that cannot be read pins the node to no hub at all: pairing, the pairing answer and the hub link
 * are all refused until the pairing is reset, as on the Linux node. Only a missing pin means "not paired".
 */
public class HubPinUnreadableTest {
    private static final String GOOD = new HubPin("https://hub.example.com", "https://hub.example.com", null).toJson();

    /** Damaged forms of a stored pin: cut short, not JSON, other JSON, or without an origin. */
    private static final String[] DAMAGED = {
            "{", "x", "null", "[]", "{}", "{\"pair\":\"https://hub.example.com\"}", "{\"link\":\"https://hub.example.com\"}",
            "{\"pair\":\"\",\"link\":\"\"}", "{\"pair\":\"not a url\",\"link\":\"::\"}",
            GOOD.substring(0, GOOD.length() / 2), GOOD.substring(0, GOOD.length() - 1),
    };

    private static void refused(String what, HubPinCheck c) { refused(what, c, "Reset pairing"); }

    // The refusal names the cause, so whoever holds the device knows a reset is the way out.
    private static void unreadable(String what, HubPinCheck c) { refused(what, c, "cannot be read"); }

    private static void refused(String what, HubPinCheck c, String says) {
        try {
            c.run();
            fail(what + ": allowed");
        } catch (HubPin.RepointException e) {
            assertTrue(what + ": " + e.getMessage(), e.getMessage().contains(says) && e.getMessage().contains("Reset pairing"));
        }
    }

    private interface HubPinCheck { void run() throws HubPin.RepointException; }

    @Test
    public void damagedPinAllowsNoHub() {
        for (String pin : DAMAGED) {
            HubPin p = HubPin.fromJson(pin);
            assertTrue(pin, p != null && p.unreadable);
            assertFalse(pin, p.allows("https://hub.example.com"));
            for (String hub : new String[]{"https://hub.example.com", "https://other.example", "https://hub.example.com:8095"}) {
                unreadable(pin + " repoint " + hub, () -> HubPin.checkRepoint(pin, hub));
                unreadable(pin + " repoint with cert " + hub, () -> HubPin.checkRepoint(pin, hub, "ab".repeat(32)));
                unreadable(pin + " answer " + hub, () -> HubPin.checkAnswer(pin, hub, "wss://" + hub.substring(8) + "/v1/nodes/connect"));
                unreadable(pin + " link " + hub, () -> HubPin.checkLink(pin, hub, null));
            }
        }
    }

    @Test
    public void missingPinIsNotPairedAndAGoodPinStillWorks() throws Exception {
        assertNull(HubPin.fromJson(null));
        assertNull(HubPin.fromJson(""));
        HubPin.checkRepoint(null, "https://other.example");                 // not paired: anything goes
        HubPin.checkLink("", "https://other.example", null);
        HubPin.checkAnswer(null, "https://other.example", "wss://other.example/v1/nodes/connect");

        HubPin p = HubPin.fromJson(GOOD);
        assertFalse(p.unreadable);
        assertEquals("https://hub.example.com", p.pairOrigin);
        HubPin.checkRepoint(GOOD, "https://hub.example.com");
        HubPin.checkLink(GOOD, "wss://hub.example.com/v1/nodes/connect", null);
        HubPin.checkAnswer(GOOD, "https://hub.example.com", "wss://hub.example.com/v1/nodes/connect");
        refused("good pin, other hub", () -> HubPin.checkRepoint(GOOD, "https://other.example"));
        assertEquals(GOOD, HubPin.fromJson(GOOD).toJson());
    }
}
