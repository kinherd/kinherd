// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.pair;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import dev.kinherd.app.ui.Problems;

import org.junit.Test;

/**
 * The hand-typed hub address (A3-06): an empty field or a documentation example is refused before anything is
 * contacted; and a key recovery that comes before the hub approved the device is not counted as tried.
 */
public class TypedHubTest {
    static String refused(String hub) {
        try { PairingPayload.requireTypedHub(hub); fail("accepted " + hub); return null; }
        catch (IllegalArgumentException e) { return e.getMessage(); }
    }

    @Test public void emptyOrExampleAddressesAreRefused() {
        assertEquals(Problems.Pairing.INVALID_HUB, Problems.pairing(refused("")));
        assertEquals(Problems.Pairing.INVALID_HUB, Problems.pairing(refused("   ")));
        assertEquals(Problems.Pairing.INVALID_HUB, Problems.pairing(refused(null)));
        for (String h : new String[]{"https://hub.example.com", "hub.example.com", "HTTPS://Hub.Example.COM:8443/x", "example.org",
                "ai.example.net", "my.hub.example"}) {
            String m = refused(h);
            assertEquals(m, Problems.Pairing.EXAMPLE_HUB, Problems.pairing(m));
        }
    }

    @Test public void realAddressesPass() {
        for (String h : new String[]{"https://hub.home.arpa", "c1.kinherd.com", "https://198.51.100.7:8443", "myexample.com", "example.company.org"})
            PairingPayload.requireTypedHub(h);
    }

    @Test public void notApprovedYetIsRecognised() {
        assertTrue(PublisherRecovery.pendingApproval(403, "{\"error\":{\"code\":\"node_pending\",\"message\":\"waiting\"}}"));
        assertFalse(PublisherRecovery.pendingApproval(403, "{\"error\":{\"code\":\"forbidden\"}}"));
        assertFalse(PublisherRecovery.pendingApproval(200, "{\"error\":{\"code\":\"node_pending\"}}"));
        assertFalse(PublisherRecovery.pendingApproval(403, "not json"));
        assertFalse(PublisherRecovery.pendingApproval(403, null));
    }
}
