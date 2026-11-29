// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.model;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

import dev.kinherd.app.recipe.RecipeStore;
import dev.kinherd.app.trust.RevocationList;
import dev.kinherd.app.trust.RevocationListTest;
import dev.kinherd.app.trust.TestKeys;
import dev.kinherd.app.trust.TrustedPublishers;

import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;

import java.io.File;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;

/** The node's signed revocation list: serials, the max-age rule, quarantine and recipes (docs/REVOCATION.md). */
public class RevocationsTest {
    @Rule public TemporaryFolder tmp = new TemporaryFolder();
    static final long NOW = 1_795_000_000_000L, H = 3600_000L;
    final TrustedPublishers trusted = TestKeys.trusted();

    static String list(long serial, String packages, String recipes) throws Exception {
        return RevocationListTest.list(TestKeys.SEED, serial, NOW - H, NOW + 48 * H, packages, recipes);
    }

    @Test public void serialNeverGoesBack() throws Exception {
        File f = new File(tmp.getRoot(), "revocations.json");
        Revocations r = new Revocations(f, "wss://hub.example.com");
        assertTrue(r.accept(list(5, "", ""), trusted, NOW).changed);
        assertTrue(r.accept(list(4, "", ""), trusted, NOW).error.startsWith("stale"));
        assertTrue(r.accept(list(5, "[{\"id\":\"x\",\"version\":\"*\"}]", ""), trusted, NOW).error.startsWith("stale")); // another list, same serial
        Revocations.Outcome same = r.accept(list(5, "", ""), trusted, NOW + H);
        assertFalse(same.changed);
        assertNull(same.error);
        assertTrue(r.accept(RevocationListTest.list(TestKeys.OTHER_SEED, 6, NOW, NOW + H, "", ""), trusted, NOW).error.startsWith("untrusted"));
        assertTrue(r.accept(RevocationListTest.list(null, 6, NOW, NOW + H, "", ""), trusted, NOW).error.startsWith("untrusted"));
        assertTrue(r.accept(RevocationListTest.list(TestKeys.SEED, 6, NOW - 48 * H, NOW - H, "", ""), trusted, NOW).error.startsWith("expired"));
        assertEquals(5, r.list().serial);
        // a restart keeps it; another hub starts over
        Revocations again = new Revocations(f, "wss://hub.example.com");
        assertEquals(5, again.list().serial);
        assertTrue(again.accept(list(4, "", ""), trusted, NOW).error.startsWith("stale"));
        Revocations other = new Revocations(f, "wss://other.example.com");
        assertNull(other.list());
        assertTrue(other.accept(list(1, "", ""), trusted, NOW).changed);
    }

    @Test public void serialStepIsCappedAndKeptWhenTheListIsUnreadable() throws Exception {
        File f = new File(tmp.getRoot(), "revocations.json");
        Revocations r = new Revocations(f, "h");
        assertTrue("no list: any serial", r.accept(list(5000, "", ""), trusted, NOW).changed);
        assertTrue(r.accept(list(1L << 53, "", ""), trusted, NOW).error.startsWith("invalid"));
        assertTrue(r.accept(list(6001, "", ""), trusted, NOW).error.startsWith("invalid"));
        Revocations.Outcome same = r.accept(list(6000, "", ""), trusted, NOW);
        assertNull(same.error);
        assertFalse("same entries: no reload", same.changed);
        assertTrue(r.accept(list(6001, "[{\"id\":\"x\",\"version\":\"*\"}]", ""), trusted, NOW).changed);
        // a stored list that no longer parses keeps its serial
        String text = new String(Files.readAllBytes(f.toPath()), StandardCharsets.UTF_8);
        org.json.JSONObject o = new org.json.JSONObject(text).put("list", "{broken");
        Files.write(f.toPath(), o.toString().getBytes(StandardCharsets.UTF_8));
        Revocations again = new Revocations(f, "h");
        assertNull(again.list());
        assertTrue(again.accept(list(6000, "", ""), trusted, NOW).error.startsWith("stale"));
        assertTrue(again.otherOwnersRefused(trusted, NOW, 24 * H) != null);
    }

    @Test public void maxAgeStopsOtherOwnersOnlyOnceListsArePublished() throws Exception {
        Revocations r = new Revocations(null, "h");
        assertNull("no list, hub silent: no rule", r.otherOwnersRefused(trusted, NOW, 24 * H));
        assertNull(r.status(trusted, NOW, 24 * H));
        r.setHubPublishes();
        assertTrue(r.otherOwnersRefused(trusted, NOW, 24 * H).contains("no revocation list"));
        r.accept(list(1, "", ""), trusted, NOW);
        assertNull(r.otherOwnersRefused(trusted, NOW, 24 * H));
        assertTrue(r.otherOwnersRefused(trusted, NOW + 25 * H, 24 * H).contains("not confirmed"));
        assertNull(r.otherOwnersRefused(trusted, NOW + 25 * H, 30 * H));
        assertTrue(r.otherOwnersRefused(trusted, NOW + 49 * H, 72 * H).contains("expired"));
        assertTrue(r.otherOwnersRefused(TrustedPublishers.of(TestKeys.OTHER_PUBLIC), NOW, 24 * H).contains("not signed"));
        assertTrue(r.status(trusted, NOW + 25 * H, 24 * H).contains("your own jobs still run"));
        assertTrue("a confirmation in the future", r.otherOwnersRefused(trusted, NOW - 2 * H, 24 * H).contains("future"));
    }

    @Test public void quarantinesWhatTheListNamesAndRevokesItsRecipes() throws Exception {
        File root = tmp.newFolder("models");
        for (String id : new String[]{"pkg-a", "pkg-b"}) {
            File d = new File(root, id);
            assertTrue(d.mkdirs());
            Files.write(new File(d, ModelRegistry.MANIFEST).toPath(), ("{\"id\":\"" + id + "\",\"version\":\"1\"}").getBytes(StandardCharsets.UTF_8));
        }
        RevocationList l = RevocationList.parse(list(3, "[{\"id\":\"pkg-a\",\"version\":\"1\"}]", "[{\"id\":\"tv\",\"version\":2}]"));
        KeyQuarantine.Result q = KeyQuarantine.enforceRevocations(l, NOW, root);
        assertEquals(1, q.moved.size());
        assertEquals("pkg-a", q.moved.get(0).id);
        assertEquals("revoked by list serial 3", q.moved.get(0).reason);
        assertFalse(new File(root, "pkg-a").exists());
        assertTrue(new File(root, "pkg-b").exists());
        assertEquals("revoked by list serial 3", KeyQuarantine.list(root).get(0).reason);
        assertTrue(KeyQuarantine.note(q.quarantined.get(0)).contains("revoked by list serial 3"));

        RecipeStore rs = new RecipeStore(null);
        rs.record("tv", 2, "applied", "", NOW, "k");
        rs.record("provision:req-1:tv", 2, "applied", "", NOW, "k"); // an add-on of the same recipe (docs/PROVISION.md)
        rs.putTweaks("effnet", dev.kinherd.app.model.ModelTweaks.fromJson(new org.json.JSONObject().put("numThreads", 2)), "k", "tv");
        rs.putTweaks("other", dev.kinherd.app.model.ModelTweaks.fromJson(new org.json.JSONObject().put("numThreads", 2)), "k", "phone");
        rs.dropRevoked(l, NOW);
        assertEquals(RecipeStore.REVOKED, rs.outcome("tv").status);
        assertEquals("revoked by list serial 3", rs.outcome("tv").notes);
        assertEquals(RecipeStore.REVOKED, rs.outcome("provision:req-1:tv").status); // add-on keys name their recipe
        assertFalse(rs.tweaks().containsKey("effnet"));
        assertTrue(rs.tweaks().containsKey("other"));
        // a later list that no longer names it: the recipe applies again
        assertEquals(java.util.List.of("tv", "provision:req-1:tv"), rs.dropRevoked(RevocationList.parse(list(4, "", "")), NOW)); // the add-on too
        assertNull(rs.outcome("tv"));
    }
}
