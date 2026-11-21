// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.pair;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

import dev.kinherd.app.trust.Ed25519;
import dev.kinherd.app.trust.TestKeys;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.After;
import org.junit.Before;
import org.junit.Test;

import java.io.File;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.util.Collections;
import java.util.List;

/** Publisher keys offered at pairing survive a restart until answered, tied to the paired hub. */
public class OfferedPublisherKeysTest {
    private static final String HUB = "https://hub.example", OTHER_HUB = "https://other.example:8443";
    private static final String A = Ed25519.keyId(TestKeys.PUBLIC), B = Ed25519.keyId(TestKeys.OTHER_PUBLIC);

    private File dir, file;

    @Before public void setUp() throws Exception {
        dir = Files.createTempDirectory("offers").toFile();
        file = new File(dir, OfferedPublisherKeys.FILE);
    }

    @After public void tearDown() {
        File[] fs = dir.listFiles();
        if (fs != null) for (File f : fs) //noinspection ResultOfMethodCallIgnored
            f.delete();
        //noinspection ResultOfMethodCallIgnored
        dir.delete();
    }

    private static JSONObject key(byte[] pk) throws Exception {
        return new JSONObject().put("keyId", Ed25519.keyId(pk)).put("publicKey", java.util.Base64.getEncoder().encodeToString(pk));
    }

    private static JSONArray both() throws Exception { return new JSONArray().put(key(TestKeys.PUBLIC)).put(key(TestKeys.OTHER_PUBLIC)); }

    private OfferedPublisherKeys offeredBoth() throws Exception {
        OfferedPublisherKeys s = OfferedPublisherKeys.load(file, HUB);
        s.offered(HUB, both(), new JSONArray(), 1234L);
        return s;
    }

    private static List<String> ids(List<OfferedPublisherKeys.Entry> es) {
        List<String> out = new java.util.ArrayList<>();
        for (OfferedPublisherKeys.Entry e : es) out.add(e.keyId);
        return out;
    }

    @Test public void offersAreWrittenAndReadBack() throws Exception {
        offeredBoth();
        assertTrue(file.isFile());
        assertFalse("written atomically: no temp file left", new File(file.getPath() + ".tmp").exists());
        JSONObject o = new JSONObject(new String(Files.readAllBytes(file.toPath()), StandardCharsets.UTF_8));
        assertEquals(1, o.getInt("v"));
        assertEquals(HUB, o.getString("hub"));
        JSONObject k = o.getJSONArray("keys").getJSONObject(0);
        assertEquals(A, k.getString("keyId"));
        assertEquals(HUB, k.getString("hub"));
        assertEquals(1234L, k.getLong("offeredAt"));
        assertEquals("pending", k.getString("state"));

        OfferedPublisherKeys again = OfferedPublisherKeys.load(file, HUB); // after a crash / power-off
        assertEquals(java.util.Arrays.asList(A, B), ids(again.entries()));
        assertEquals(2, again.count(OfferedPublisherKeys.State.PENDING));
        assertEquals(TestKeys.configEntry().replace(" ", ""), again.entries().get(0).key().toString().replace(" ", ""));
    }

    @Test public void ignoreAndRemovePersist() throws Exception {
        OfferedPublisherKeys s = offeredBoth();
        assertTrue(s.ignore(B));
        assertTrue(s.remove(A));
        OfferedPublisherKeys again = OfferedPublisherKeys.load(file, HUB);
        assertEquals(Collections.singletonList(B), ids(again.entries()));
        assertEquals(OfferedPublisherKeys.State.IGNORED, again.entries().get(0).state);
        assertEquals(0, again.count(OfferedPublisherKeys.State.PENDING));
        assertEquals(1, again.count(OfferedPublisherKeys.State.IGNORED));
    }

    @Test public void answeredTrustRemovesIgnoreKeepsDismissLeavesPending() throws Exception {
        OfferedPublisherKeys s = offeredBoth();
        s.answered(A, null); // back / outside the dialog
        assertEquals(2, s.count(OfferedPublisherKeys.State.PENDING));
        s.answered(A, true);
        s.answered(B, false);
        OfferedPublisherKeys again = OfferedPublisherKeys.load(file, HUB);
        assertEquals(Collections.singletonList(B), ids(again.entries()));
        assertEquals(OfferedPublisherKeys.State.IGNORED, again.entries().get(0).state);
        assertTrue("an answered Trust is never offered again", again.toReoffer(Collections.emptyList(), Collections.emptyList()).isEmpty());
    }

    @Test public void reofferOnlyPendingUntrustedAndNotQueued() throws Exception {
        OfferedPublisherKeys s = offeredBoth();
        assertEquals(java.util.Arrays.asList(A, B), ids(s.toReoffer(Collections.emptyList(), Collections.emptyList())));
        assertEquals("already in the prompt queue: no duplicate", Collections.singletonList(B),
                ids(s.toReoffer(Collections.emptyList(), Collections.singletonList(A))));
        assertEquals("trusted by another path", Collections.singletonList(A),
                ids(s.toReoffer(Collections.singletonList(B.toUpperCase(java.util.Locale.ROOT)), Collections.emptyList())));
        s.ignore(A);
        assertEquals("ignored keys are not offered automatically", Collections.singletonList(B),
                ids(s.toReoffer(Collections.emptyList(), Collections.emptyList())));
    }

    @Test public void pruneRemovesKeysTrustedByAnyPath() throws Exception {
        OfferedPublisherKeys s = offeredBoth();
        assertEquals(1, s.prune(Collections.singletonList(A)));
        assertEquals(Collections.singletonList(B), ids(OfferedPublisherKeys.load(file, HUB).entries()));
        assertEquals(0, s.prune(Collections.singletonList(A)));
    }

    @Test public void acceptedAtPairingIsRemovedAndReofferMakesIgnoredPendingAgain() throws Exception {
        OfferedPublisherKeys s = offeredBoth();
        s.ignore(B);
        s.offered(HUB, new JSONArray().put(key(TestKeys.OTHER_PUBLIC)), new JSONArray().put(key(TestKeys.PUBLIC)), 99L);
        assertEquals(Collections.singletonList(B), ids(s.entries()));
        assertEquals(OfferedPublisherKeys.State.PENDING, s.entries().get(0).state);
        assertEquals("first offer time kept", 1234L, s.entries().get(0).offeredAt);
    }

    @Test public void resetClearsTheStore() throws Exception {
        OfferedPublisherKeys s = offeredBoth();
        s.clear();
        assertFalse(file.exists());
        assertTrue(OfferedPublisherKeys.load(file, HUB).entries().isEmpty());
    }

    @Test public void tiedToThePairedHub() throws Exception {
        offeredBoth();
        assertTrue("unpaired: nothing is offered", OfferedPublisherKeys.load(file, null).entries().isEmpty());
        assertFalse("and the stale file is gone", file.exists());

        offeredBoth();
        OfferedPublisherKeys other = OfferedPublisherKeys.load(file, OTHER_HUB);
        assertTrue("paired with another hub: the old offers are dropped", other.entries().isEmpty());
        assertEquals(OTHER_HUB, other.hub());

        OfferedPublisherKeys s = offeredBoth();
        s.offered(OTHER_HUB, new JSONArray().put(key(TestKeys.OTHER_PUBLIC)), new JSONArray(), 5L);
        assertEquals("pairing with another hub replaces the offers", Collections.singletonList(B), ids(s.entries()));
        assertEquals(OTHER_HUB, OfferedPublisherKeys.load(file, OTHER_HUB).entries().get(0).hub);

        s.bindTo(HUB);
        assertTrue(s.entries().isEmpty());
        assertEquals("same hub (other URL form): kept", HUB, OfferedPublisherKeys.load(file, "wss://HUB.example:443/node").hub());
    }

    @Test public void malformedAndTamperedEntriesAreDropped() throws Exception {
        String wrongId = "{\"keyId\":\"" + A + "\",\"publicKey\":\"" + java.util.Base64.getEncoder().encodeToString(TestKeys.OTHER_PUBLIC) + "\"}";
        Files.write(file.toPath(), ("{\"v\":1,\"hub\":\"" + HUB + "\",\"keys\":[{\"publicKey\":\"junk\"}," + wrongId + "]}").getBytes(StandardCharsets.UTF_8));
        List<OfferedPublisherKeys.Entry> es = OfferedPublisherKeys.load(file, HUB).entries();
        assertEquals("the keyId is recomputed from the key", Collections.singletonList(B), ids(es));

        Files.write(file.toPath(), "not json".getBytes(StandardCharsets.UTF_8));
        OfferedPublisherKeys s = OfferedPublisherKeys.load(file, HUB);
        assertTrue(s.entries().isEmpty());
        assertEquals(HUB, s.hub());
        assertNull(OfferedPublisherKeys.load(new File(dir, "missing.json"), null).hub());
    }
}
