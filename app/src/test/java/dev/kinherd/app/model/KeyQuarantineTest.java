// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.model;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;

import dev.kinherd.app.config.GatewayConfig;
import dev.kinherd.app.config.TrustEdits;
import dev.kinherd.app.trust.CanonicalJson;
import dev.kinherd.app.trust.Ed25519;
import dev.kinherd.app.trust.TestKeys;

import org.json.JSONObject;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;

import java.io.File;
import java.io.InputStream;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.time.Instant;
import java.util.Base64;
import java.util.List;

/**
 * A trust update that removes a publisher key (the shared vector: A → A+B → B) quarantines A's packages before the
 * registry scans again; C's package is untouched; the quarantine survives restarts and a package signed by a trusted
 * key installs in its place.
 */
public class KeyQuarantineTest {
    static final String TOKEN = "sk-aigw-" + "t".repeat(32);
    static final long NOW = Instant.parse("2026-11-19T12:00:00Z").toEpochMilli();
    static final byte[] SEED_C = new byte[32];
    static { for (int i = 0; i < 32; i++) SEED_C[i] = (byte) (200 + i); }

    @Rule public TemporaryFolder tmp = new TemporaryFolder();

    static String entry(byte[] seed) {
        byte[] pk = Ed25519.publicKey(seed);
        return "{\"keyId\":\"" + Ed25519.keyId(pk) + "\",\"publicKey\":\"" + Base64.getEncoder().encodeToString(pk) + "\"}";
    }

    static String vector() throws Exception {
        try (InputStream in = KeyQuarantineTest.class.getClassLoader().getResourceAsStream("trust-update-vector.json")) {
            return new String(in.readAllBytes(), StandardCharsets.UTF_8);
        }
    }

    /** A package directory {@code id} signed with {@code seed}. */
    static void signedPackage(File root, String id, byte[] seed) throws Exception {
        byte[] model = ("fake model " + id).getBytes(StandardCharsets.UTF_8);
        JSONObject m = ModelManifestTest.clip().put("id", id).put("file", "m.tflite").put("sha256", Hashing.sha256Hex(model));
        File d = new File(root, id);
        d.mkdirs();
        Files.write(new File(d, "m.tflite").toPath(), model);
        Files.write(new File(d, ModelRegistry.MANIFEST).toPath(), TestKeys.sign(CanonicalJson.parseObject(m.toString()), seed).getBytes(StandardCharsets.UTF_8));
    }

    static ModelRegistry.Scan scan(GatewayConfig cfg, File... roots) {
        return new ModelRegistry(PackageVerifier.all(new Sha256Verifier(), new SignatureVerifier(cfg.requireSignature, cfg.trustedPublishers))).scan(roots);
    }

    @Test public void removedKeyQuarantinesItsPackages() throws Exception {
        File installed = tmp.newFolder("installed"), adb = tmp.newFolder("models"), state = new File(tmp.getRoot(), "publisher-keys.json");
        String conf = "{\"role\":\"node\",\"name\":\"tv\",\"listen\":false,\"hub\":{\"url\":\"wss://hub.example/v1/nodes/connect\",\"transport\":\"websocket\"},"
                + "\"trustedPublishers\":[" + TestKeys.configEntry() + "," + entry(SEED_C) + "]}";
        GatewayConfig before = GatewayConfig.parse(conf, "x", TOKEN, null);
        signedPackage(installed, "pkg-a", TestKeys.SEED);
        signedPackage(adb, "pkg-a2", TestKeys.SEED);
        signedPackage(installed, "pkg-c", SEED_C);

        KeyQuarantine.Result first = KeyQuarantine.enforce(state, before.trustedPublishers.keyIds(), NOW, installed, adb);
        assertTrue(first.moved.isEmpty() && first.revoked.isEmpty() && first.errors.isEmpty());
        assertEquals(List.of("pkg-a", "pkg-a2", "pkg-c"), List.copyOf(scan(before, installed, adb).accepted.keySet()));

        // the hub's trust frame removes A
        String frame = new JSONObject().put("type", "trust").put("updates", new JSONObject(vector()).getJSONArray("updates")).toString();
        TrustEdits.Result r = TrustEdits.apply(conf, frame, NOW, TOKEN, "x");
        GatewayConfig after = GatewayConfig.parse(r.text, "x", TOKEN, null);
        String a = Ed25519.keyId(TestKeys.PUBLIC);
        assertFalse(after.trustedPublishers.keyIds().contains(a));

        // what the core does on the reload that follows
        KeyQuarantine.Result q = KeyQuarantine.enforce(state, after.trustedPublishers.keyIds(), NOW + 1000, installed, adb);
        assertEquals(java.util.Set.of(a), q.revoked);
        assertEquals(2, q.moved.size());
        assertEquals(2, q.quarantined.size());
        for (KeyQuarantine.Entry e : q.moved) {
            assertEquals(a, e.keyId);
            assertTrue(e.dir.getName(), e.dir.getName().startsWith(e.id + "@" + e.version + "-"));
            assertEquals(KeyQuarantine.DIR, e.dir.getParentFile().getName());
            assertTrue(new File(e.dir, "m.tflite").isFile());
        }
        assertFalse(new File(installed, "pkg-a").exists());
        assertFalse(new File(adb, "pkg-a2").exists());
        ModelRegistry.Scan s = scan(after, installed, adb);
        assertEquals(List.of("pkg-c"), List.copyOf(s.accepted.keySet()));
        assertTrue(s.rejected.toString(), s.rejected.isEmpty());
        String note = KeyQuarantine.note(q.moved.get(0));
        assertTrue(note, note.contains("taken out of service") && note.contains(a) && note.contains("install it again"));

        // a restart: nothing new moves, the quarantine is still listed, the package does not load
        KeyQuarantine.Result again = KeyQuarantine.enforce(state, after.trustedPublishers.keyIds(), NOW + 2000, installed, adb);
        assertTrue(again.moved.isEmpty());
        assertEquals(2, again.quarantined.size());
        assertEquals(java.util.Set.of("pkg-a", "pkg-a2"), java.util.Set.of(again.quarantined.get(0).id, again.quarantined.get(1).id));

        // installed again, signed by the trusted key B: it loads, the old copy stays in quarantine
        signedPackage(installed, "pkg-a", TestKeys.OTHER_SEED);
        assertTrue(KeyQuarantine.enforce(state, after.trustedPublishers.keyIds(), NOW + 3000, installed, adb).moved.isEmpty());
        assertEquals(List.of("pkg-a", "pkg-c"), List.copyOf(scan(after, installed, adb).accepted.keySet()));
    }

    @Test public void traversalVersionStaysInsideTheQuarantine() throws Exception {
        File root = tmp.newFolder("models"), state = new File(tmp.getRoot(), "publisher-keys.json");
        String a = Ed25519.keyId(TestKeys.PUBLIC);
        File d = new File(root, "evil");
        d.mkdirs();
        Files.write(new File(d, ModelRegistry.MANIFEST).toPath(), ("{\"id\":\"evil\",\"version\":\"../../../x\",\"signature\":{\"keyId\":\"" + a
                + "\",\"sig\":\"AA==\"}}").getBytes(StandardCharsets.UTF_8));
        KeyQuarantine.enforce(state, List.of(a), NOW, root);
        KeyQuarantine.Result q = KeyQuarantine.enforce(state, List.of(), NOW, root);
        assertTrue(q.errors.toString(), q.errors.isEmpty());
        assertEquals(1, q.moved.size());
        assertEquals(new File(root, KeyQuarantine.DIR).getCanonicalFile(), q.moved.get(0).dir.getCanonicalFile().getParentFile());
        assertTrue(q.moved.get(0).dir.getName(), q.moved.get(0).dir.getName().startsWith("evil@unknown-"));
        assertFalse(new File(tmp.getRoot().getParentFile(), "x-" + NOW / 1000).exists());
    }

    @Test public void editedConfigCountsAndReTrustingClearsTheRevocation() throws Exception {
        File installed = tmp.newFolder("installed"), state = new File(tmp.getRoot(), "publisher-keys.json");
        String a = Ed25519.keyId(TestKeys.PUBLIC), c = Ed25519.keyId(Ed25519.publicKey(SEED_C));
        signedPackage(installed, "pkg-a", TestKeys.SEED);
        KeyQuarantine.enforce(state, List.of(a, c), NOW, installed);
        KeyQuarantine.Result q = KeyQuarantine.enforce(state, List.of(c), NOW, installed); // A deleted from gateway.conf by hand
        assertEquals(1, q.moved.size());
        assertTrue(new JSONObject(new String(Files.readAllBytes(state.toPath()), StandardCharsets.UTF_8)).getJSONObject("revoked").has(a));
        KeyQuarantine.Result back = KeyQuarantine.enforce(state, List.of(a, c), NOW, installed);
        assertTrue(back.revoked.isEmpty());
        assertEquals(1, back.quarantined.size()); // stays aside until installed again
    }
}
