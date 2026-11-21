// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.pair;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import dev.kinherd.app.trust.Ed25519;
import dev.kinherd.app.trust.TestKeys;

import org.json.JSONArray;
import org.junit.Test;

import java.io.File;
import java.nio.file.Files;
import java.util.Base64;
import java.util.Collections;

/** A node paired before offers were persisted asks its hub again, and still confirms each key on screen. */
public class PublisherRecoveryTest {
    private static final String A = Ed25519.keyId(TestKeys.PUBLIC), B = Ed25519.keyId(TestKeys.OTHER_PUBLIC);
    private static final String PK_A = Base64.getEncoder().encodeToString(TestKeys.PUBLIC), PK_B = Base64.getEncoder().encodeToString(TestKeys.OTHER_PUBLIC);

    @Test public void fetchesOnlyWhenPairedWithAScreenLinkedAndNothingTrustedOrRecorded() {
        assertTrue(PublisherRecovery.shouldFetch(true, false, true, 0, 0, false, false));
        assertFalse("not paired", PublisherRecovery.shouldFetch(false, false, true, 0, 0, false, false));
        assertFalse("headless devices keep their rule", PublisherRecovery.shouldFetch(true, true, true, 0, 0, false, false));
        assertFalse("headless even when asked", PublisherRecovery.shouldFetch(true, true, true, 0, 0, false, true));
        assertFalse("no hub link (core not up)", PublisherRecovery.shouldFetch(true, false, false, 0, 0, false, false));
        assertFalse("a publisher is trusted", PublisherRecovery.shouldFetch(true, false, true, 1, 0, false, false));
        assertFalse("an offer (pending or ignored) is on record", PublisherRecovery.shouldFetch(true, false, true, 0, 1, false, false));
        assertFalse("at most once per start", PublisherRecovery.shouldFetch(true, false, true, 0, 0, true, false));
        assertTrue("unless the person asks in Settings", PublisherRecovery.shouldFetch(true, false, true, 0, 0, true, true));
        assertFalse("Settings never asks when something is trusted", PublisherRecovery.shouldFetch(true, false, true, 1, 0, true, true));
    }

    @Test public void parsesAndValidatesLikePairingOffers() throws Exception {
        String body = "{\"publishers\":[{\"keyId\":\"" + A + "\",\"publicKey\":\"" + PK_A + "\",\"name\":\"main\"},"
                + "{\"keyId\":\"" + A + "\",\"publicKey\":\"" + PK_B + "\"}," // keyId lies: recomputed from the key
                + "{\"publicKey\":\"junk\"},{\"keyId\":\"x\"},"
                + "{\"keyId\":\"" + A + "\",\"publicKey\":\"" + PK_A + "\"}]}"; // listed twice: one prompt
        JSONArray keys = PublisherRecovery.parse(body);
        assertEquals(2, keys.length());
        assertEquals(A, keys.getJSONObject(0).getString("keyId"));
        assertEquals(PK_A, keys.getJSONObject(0).getString("publicKey"));
        assertEquals(B, keys.getJSONObject(1).getString("keyId"));
        assertEquals(0, PublisherRecovery.parse("{\"publishers\":[]}").length());
    }

    @Test public void refusesBodiesThatAreNotAPublisherList() {
        for (String bad : new String[]{null, "", "[]", "{\"error\":\"pending\"}", "{\"publishers\":{}}", "<html>"}) {
            try { PublisherRecovery.parse(bad); fail(bad); } catch (IllegalArgumentException expected) {}
        }
    }

    @Test public void recoveredKeysArePendingOffersNeverTrusted() throws Exception {
        File dir = Files.createTempDirectory("recovery").toFile();
        File f = new File(dir, OfferedPublisherKeys.FILE);
        try {
            OfferedPublisherKeys store = OfferedPublisherKeys.load(f, "https://hub.example");
            JSONArray keys = PublisherRecovery.parse("{\"publishers\":[{\"keyId\":\"" + A + "\",\"publicKey\":\"" + PK_A + "\"}]}");
            store.offered("https://hub.example", keys, new JSONArray(), 1L);
            assertEquals(1, store.count(OfferedPublisherKeys.State.PENDING));
            assertEquals("asked on screen, like a pairing offer", Collections.singletonList(A),
                    java.util.Collections.singletonList(store.toReoffer(Collections.emptyList(), Collections.emptyList()).get(0).keyId));
            assertFalse("now on record: not fetched again", PublisherRecovery.shouldFetch(true, false, true, 0, store.entries().size(), false, false));
            assertEquals(1, OfferedPublisherKeys.load(f, "https://hub.example").entries().size());
        } finally {
            //noinspection ResultOfMethodCallIgnored
            f.delete();
            //noinspection ResultOfMethodCallIgnored
            dir.delete();
        }
    }
}
