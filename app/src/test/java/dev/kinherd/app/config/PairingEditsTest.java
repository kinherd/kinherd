// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.config;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotEquals;
import static org.junit.Assert.assertTrue;

import dev.kinherd.app.trust.Ed25519;
import dev.kinherd.app.trust.TestKeys;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;

import java.io.File;
import java.util.ArrayList;
import java.util.List;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.Future;
import java.util.concurrent.TimeUnit;

/**
 * gateway.conf edits around pairing: automatic recipes are never switched on by a (re-)pairing, a reset keeps the
 * owner's choice (and can forget the old hub's keys), a Trust is checked after the write, and concurrent edits
 * through {@link ConfFile} lose nothing.
 */
public class PairingEditsTest {
    @Rule public TemporaryFolder tmp = new TemporaryFolder();

    static final String TOKEN = "n".repeat(40);
    static final String WS = "wss://hub.example.com/v1/nodes/connect";
    /** A node config that validates (a bare "{}" would be a standalone gateway, which needs TLS material). */
    static final String NODE = "{\"role\":\"node\",\"hub\":{\"url\":\"" + WS + "\",\"transport\":\"websocket\"}}";

    static JSONArray key() throws Exception { return new JSONArray().put(new JSONObject(TestKeys.configEntry())); }

    static JSONArray otherKey() throws Exception {
        return new JSONArray().put(new JSONObject().put("keyId", Ed25519.keyId(TestKeys.OTHER_PUBLIC))
                .put("publicKey", java.util.Base64.getEncoder().encodeToString(TestKeys.OTHER_PUBLIC)));
    }

    // ---- automatic recipes after pairing (A3-03) ----

    @Test public void aFirstPairingStartsWithAutomaticRecipesOff() throws Exception {
        assertFalse(ConfigEdits.autoApplyAfterPairing("", true, false, null));       // QR with keyIds: verified, still off
        assertFalse(ConfigEdits.autoApplyAfterPairing("{}", true, true, null));      // a provisioning file that does not say
        assertFalse(ConfigEdits.autoApplyAfterPairing("", false, false, null));
    }

    @Test public void reParingKeepsTheOwnersChoice() throws Exception {
        String off = new JSONObject(NODE).put("autoApplyRecipes", false).put("trustedPublishers", key()).toString();
        assertFalse("verified keys must not turn it on again", ConfigEdits.autoApplyAfterPairing(off, true, false, null));
        String on = "{\"autoApplyRecipes\":true}";
        assertTrue(ConfigEdits.autoApplyAfterPairing(on, false, false, null));
        // the reset keeps it, so the next pairing still sees the choice
        String paired = ConfigEdits.paired(off, WS, null, "hub", key(), false, TOKEN, "TV").text;
        String reset = ConfigEdits.resetPairing(paired, false);
        assertTrue(new JSONObject(reset).has("autoApplyRecipes"));
        assertFalse(ConfigEdits.autoApplyAfterPairing(reset, true, false, null));
        assertFalse(new JSONObject(reset).has("hub"));
    }

    @Test public void onlyAProvisioningFileThatAsksTurnsItOn() throws Exception {
        assertTrue(ConfigEdits.autoApplyAfterPairing("", true, true, true));
        assertFalse("unverified keys", ConfigEdits.autoApplyAfterPairing("", false, true, true));
        assertFalse(ConfigEdits.autoApplyAfterPairing("{\"autoApplyRecipes\":true}", true, true, false));
        // the same request from the app (or the intent) never decides it
        assertFalse(ConfigEdits.autoApplyAfterPairing("", true, false, true));
    }

    @Test public void resetCanForgetTheOldHubsKeys() throws Exception {
        String conf = ConfigEdits.paired(new JSONObject(NODE).put("_trust", new JSONObject().put("serial", 3)).toString(), WS, null, "hub", key(), true, TOKEN, "TV").text;
        JSONObject kept = new JSONObject(ConfigEdits.resetPairing(conf, false));
        assertEquals(1, kept.getJSONArray("trustedPublishers").length());
        assertTrue(kept.getBoolean("autoApplyRecipes"));
        JSONObject forgot = new JSONObject(ConfigEdits.resetPairing(conf, true));
        assertFalse(forgot.has("trustedPublishers"));
        assertFalse(forgot.has("_trust"));
        assertTrue(forgot.getBoolean("autoApplyRecipes"));
    }

    // ---- a gateway.conf nobody can read ----

    /** The texts of Android's org.json: the whole file, or the value that has the wrong type. */
    @Test public void aBrokenFileIsReportedWithoutItsText() {
        String conf = "{\"hub\":{\"token\":\"" + TOKEN + "\",, }";
        assertEquals("gateway.conf is not valid JSON (at character 62 of the file)",
                ConfigException.notJson(new JSONException("Expected literal value at character 62 of " + conf)).getMessage());
        assertEquals("gateway.conf is not valid JSON",
                ConfigException.notJson(new JSONException("Value " + TOKEN + " of type java.lang.String cannot be converted to JSONObject")).getMessage());
        List<String> said = new ArrayList<>();
        for (java.util.concurrent.Callable<?> use : List.<java.util.concurrent.Callable<?>>of(() -> GatewayConfig.parse(conf, "TV", null, null),
                () -> ConfigEdits.set(conf, "autoApplyRecipes", true, null, "TV"), () -> TrustEdits.apply(conf, "{}", 0, null, "TV"))) {
            try { said.add("accepted: " + use.call()); } catch (Exception e) { said.add(e.getMessage()); }
        }
        assertEquals(java.util.Collections.nCopies(3, "gateway.conf is not valid JSON"), said); // all three ask notJson
    }

    /** Pairing asks this before it redeems the code; only a reset moves the file out of the way. */
    @Test public void aBrokenFileStopsPairingAndOnlyAResetMovesItAside() throws Exception {
        File f = tmp.newFile("gateway.conf"), bad = new File(tmp.getRoot(), "gateway.conf.bad");
        for (String broken : new String[]{"{\"requireSignature\": true,, }", "{\"requireSignature\": true, \"memoryBudgetMB\": \"lots\"}"}) {
            java.nio.file.Files.write(f.toPath(), broken.getBytes("UTF-8"));
            try { ConfigEdits.checkPairable(ConfFile.read(f), "TV"); org.junit.Assert.fail("accepted " + broken); } catch (ConfigException expected) { }
            assertEquals(broken, ConfFile.read(f));
            String said = ConfigEdits.resetPairing(f, false, "TV");
            assertTrue(said, said.contains("is now gateway.conf.bad") && said.contains("except \"requireSignature\": true"));
            assertEquals(broken, ConfFile.read(bad)); // nothing the owner wrote is lost
            JSONObject next = new JSONObject(ConfigEdits.paired(ConfFile.read(f), WS, null, "hub", null, false, TOKEN, "TV").text);
            assertTrue(next.getBoolean("requireSignature"));
            assertFalse(next.has("memoryBudgetMB"));
        }
    }

    @Test public void onlyARequireSignatureThatIsNotFalseOutlivesABrokenFile() throws Exception {
        File f = new File(tmp.getRoot(), "gateway.conf");
        for (String rule : new String[]{"\"requireSignature\":true", "'requireSignature' : TRUE", "requireSignature = true", "\"requireSignature\": \"true\"",
                "\"requireSignature\": tru", "\"requireSignature\": false, \"requireSignature\": true"}) {
            java.nio.file.Files.write(f.toPath(), ("{" + rule + ",, \"port\": }").getBytes("UTF-8"));
            ConfigEdits.resetPairing(f, true, "TV");
            assertTrue(rule, new JSONObject(ConfFile.read(f)).getBoolean("requireSignature"));
        }
        for (String rule : new String[]{"\"requireSignature\":  false", "\"requireSignature\": \"false\"", "\"_requireSignature\": true", "\"port\": true"}) {
            java.nio.file.Files.write(f.toPath(), ("{" + rule + ",, \"port\": }").getBytes("UTF-8"));
            String said = ConfigEdits.resetPairing(f, false, "TV");
            assertFalse(said, said.contains("except"));
            assertFalse(rule, f.exists());
        }
    }

    @Test public void aResetKeepsAFileThatCanBePairedAgain() throws Exception {
        File f = tmp.newFile("gateway.conf");
        for (String good : new String[]{"", "{}", new JSONObject(NODE).put("requireSignature", true).toString()}) {
            java.nio.file.Files.write(f.toPath(), good.getBytes("UTF-8"));
            ConfigEdits.checkPairable(good, "TV");
            assertEquals(null, ConfigEdits.resetPairing(f, false, "TV"));
            assertTrue(f.exists());
            assertFalse(new JSONObject(ConfFile.read(f)).has("hub"));
        }
        assertTrue(new JSONObject(ConfFile.read(f)).getBoolean("requireSignature"));
        assertFalse(new File(tmp.getRoot(), "gateway.conf.bad").exists());
    }

    // ---- Trust (A3-01) ----

    @Test public void trustIsCheckedInTheWrittenConfig() throws Exception {
        String conf = ConfigEdits.trustPublishers(NODE, key(), TOKEN, "TV").text;
        assertTrue(ConfigEdits.trusts(conf, key()));
        assertFalse(ConfigEdits.trusts(conf, otherKey()));
        assertFalse(ConfigEdits.trusts("{}", key()));
        assertFalse(ConfigEdits.trusts("not json", key()));
    }

    // ---- one owner of gateway.conf edits (A3-11, A3-14) ----

    @Test public void concurrentEditsLoseNothing() throws Exception {
        File f = tmp.newFile("gateway.conf");
        ConfFile.writeAtomically(f, "{}", false);
        int n = 40;
        ExecutorService pool = Executors.newFixedThreadPool(4);
        CountDownLatch go = new CountDownLatch(1);
        List<Future<?>> all = new ArrayList<>();
        for (int i = 0; i < n; i++) {
            String k = "k" + i;
            all.add(pool.submit(() -> {
                go.await();
                return ConfFile.edit(f, cur -> {
                    JSONObject o = cur.isEmpty() ? new JSONObject() : new JSONObject(cur);
                    Thread.sleep(1); // widen the read-modify-write window
                    return o.put(k, true).toString();
                });
            }));
        }
        go.countDown();
        for (Future<?> x : all) x.get(10, TimeUnit.SECONDS);
        pool.shutdown();
        JSONObject o = new JSONObject(ConfFile.read(f));
        for (int i = 0; i < n; i++) assertTrue("lost k" + i, o.optBoolean("k" + i));
    }

    @Test public void aTrustAndARecipeMergeBothSurvive() throws Exception {
        File f = tmp.newFile("gateway.conf");
        ConfFile.writeAtomically(f, NODE, false);
        Thread trust = new Thread(() -> {
            try { ConfFile.edit(f, cur -> ConfigEdits.trustPublishers(cur, key(), TOKEN, "TV").text); }
            catch (Exception e) { throw new RuntimeException(e); }
        });
        Thread recipe = new Thread(() -> {
            try { ConfFile.edit(f, cur -> ConfigEdits.mergeRecipe(cur, new JSONObject().put("memoryBudgetMB", 800), TOKEN, "TV").text); }
            catch (Exception e) { throw new RuntimeException(e); }
        });
        trust.start(); recipe.start(); trust.join(); recipe.join();
        JSONObject o = new JSONObject(ConfFile.read(f));
        assertEquals(800, o.getInt("memoryBudgetMB"));
        assertTrue(ConfigEdits.trusts(o.toString(), key()));
    }

    @Test public void editsReturnTheTextOnDiskAndSkipNoOps() throws Exception {
        File f = new File(tmp.getRoot(), "missing.conf");
        assertEquals("", ConfFile.read(f));
        long v = ConfFile.version();
        assertEquals("", ConfFile.edit(f, cur -> null));
        assertEquals(v, ConfFile.version());
        assertEquals("{}", ConfFile.edit(f, cur -> "{}"));
        assertEquals(v + 1, ConfFile.version());
        assertEquals("{}", ConfFile.edit(f, cur -> cur)); // unchanged: no write
        assertEquals(v + 1, ConfFile.version());
    }

    @Test public void stampTellsApartStatesThatXorTheSame() {
        // lastModified ^ length: 1000 ^ 3 == 1003 ^ 0; the old cache key could not tell these apart
        assertEquals(1000L ^ 3L, 1003L ^ 0L);
        assertNotEquals(ConfFile.stamp(0, true, 1000, 3), ConfFile.stamp(0, true, 1003, 0));
        assertNotEquals(ConfFile.stamp(0, true, 1000, 3), ConfFile.stamp(1, true, 1000, 3)); // a write here bumps it
        assertNotEquals(ConfFile.stamp(0, true, 0, 0), ConfFile.stamp(0, false, 0, 0));
    }
}
