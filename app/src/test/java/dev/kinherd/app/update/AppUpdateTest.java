// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.update;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;

import java.io.ByteArrayInputStream;
import java.io.File;
import java.io.InputStream;
import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

import dev.kinherd.app.trust.CanonicalJson;
import dev.kinherd.app.trust.TestKeys;
import dev.kinherd.app.trust.TrustedPublishers;

public class AppUpdateTest {
    @Rule public TemporaryFolder tmp = new TemporaryFolder();

    private static String hex(byte[] b) {
        StringBuilder s = new StringBuilder();
        for (byte x : b) s.append(String.format("%02x", x & 0xff));
        return s.toString();
    }

    private static String sha(byte[] b) throws Exception { return hex(MessageDigest.getInstance("SHA-256").digest(b)); }

    static final byte[] APK = "PK fake apk v2".getBytes(StandardCharsets.UTF_8);

    /** A manifest like the hub serves: litert2 + nnapi release APKs and a litert2 debug APK. */
    static Map<String, Object> manifest(long versionCode) throws Exception {
        Map<String, Object> d = new LinkedHashMap<>();
        d.put("type", "update");
        d.put("schema", 1);
        d.put("channel", "stable");
        d.put("release", "node-v0.2.0");
        d.put("version", "0.2.0");
        d.put("publishedAt", "2026-11-19T12:00:00Z");
        d.put("notes", "Faster");
        List<Object> arts = new ArrayList<>();
        for (String[] a : new String[][]{{"app-litert2-release.apk", "android-litert2", "release"}, {"app-nnapi-release.apk", "android-nnapi", "release"},
                {"app-litert2-debug.apk", "android-litert2", "debug"}}) {
            Map<String, Object> m = new LinkedHashMap<>();
            m.put("name", a[0]);
            m.put("platform", a[1]);
            m.put("kind", "apk");
            m.put("buildType", a[2]);
            m.put("url", "/downloads/node-v0.2.0/" + a[0]);
            m.put("sha256", sha(APK));
            m.put("size", APK.length);
            m.put("versionCode", versionCode);
            arts.add(m);
        }
        d.put("artifacts", arts);
        return d;
    }

    private static Map<String, Object> reparse(Map<String, Object> d) throws Exception { return CanonicalJson.parseObject(CanonicalJson.write(d)); }

    @Test public void picksThisBuildsApk() throws Exception {
        String json = TestKeys.sign(reparse(manifest(2000)), TestKeys.SEED);
        AppUpdate.Offer o = AppUpdate.check(json, TestKeys.trusted(), "stable", "nnapi", "release", 2);
        assertNotNull(o);
        assertEquals("app-nnapi-release.apk", o.name);
        assertEquals("/downloads/node-v0.2.0/app-nnapi-release.apk", o.url);
        assertEquals(2000, o.versionCode);
        assertEquals("0.2.0", o.version);
        assertEquals("Faster", o.notes);
        AppUpdate.Offer d = AppUpdate.check(json, TestKeys.trusted(), "stable", "litert2", "debug", 2);
        assertEquals("app-litert2-debug.apk", d.name);
    }

    @Test public void nothingNewer() throws Exception {
        String json = TestKeys.sign(reparse(manifest(2000)), TestKeys.SEED);
        assertNull(AppUpdate.check(json, TestKeys.trusted(), "stable", "litert2", "release", 2000));
        assertNull(AppUpdate.check(json, TestKeys.trusted(), "stable", "litert2", "release", 3000)); // never a downgrade
        assertNull(AppUpdate.check(json, TestKeys.trusted(), "stable", "otherflavor", "release", 1));
    }

    @Test public void refusesUntrustedTamperedAndUnsigned() throws Exception {
        String good = TestKeys.sign(reparse(manifest(2000)), TestKeys.SEED);
        expectRefused(TestKeys.sign(reparse(manifest(2000)), TestKeys.OTHER_SEED), TestKeys.trusted(), "untrusted");
        expectRefused(good.replace("Faster", "Slower"), TestKeys.trusted(), "does not verify");
        expectRefused(good.replace("\"versionCode\":2000", "\"versionCode\":9000"), TestKeys.trusted(), "does not verify");
        expectRefused(CanonicalJson.write(reparse(manifest(2000))), TestKeys.trusted(), "not signed");
        expectRefused(good, TrustedPublishers.NONE, "no trusted publisher key");
        Map<String, Object> wrongUrl = manifest(2000);
        ((Map<String, Object>) ((List<?>) wrongUrl.get("artifacts")).get(0)).put("url", "https://evil.example/x.apk");
        expectRefused(TestKeys.sign(reparse(wrongUrl), TestKeys.SEED), TestKeys.trusted(), "bad apk entry");
        Map<String, Object> beta = manifest(2000);
        beta.put("channel", "beta");
        expectRefused(TestKeys.sign(reparse(beta), TestKeys.SEED), TestKeys.trusted(), "channel");
    }

    private static void expectRefused(String json, TrustedPublishers keys, String why) {
        try {
            AppUpdate.check(json, keys, "stable", "litert2", "release", 1);
            fail("accepted: " + why);
        } catch (AppUpdate.UpdateException e) {
            assertTrue(e.getMessage() + " lacks " + why, e.getMessage().contains(why));
        }
    }

    /** The hub's own signing (server/internal/releases + kinherd sign, TestKeys.SEED) verifies here byte for byte. */
    @Test public void hubSignedVector() throws Exception {
        String json;
        try (InputStream in = getClass().getClassLoader().getResourceAsStream("hub-signed-update.json")) {
            json = new String(in.readAllBytes(), StandardCharsets.UTF_8);
        }
        AppUpdate.Offer o = AppUpdate.check(json, TestKeys.trusted(), "stable", "litert2", "release", 2);
        assertNotNull(o);
        assertEquals("node-v0.5.0", o.release);
        assertEquals(5000, o.versionCode);
        assertEquals("app-litert2-release.apk", o.name);
        assertEquals(sha("apk litert2 release".getBytes(StandardCharsets.UTF_8)), o.sha256);
    }

    @Test public void downloadChecksSizeAndHash() throws Exception {
        String json = TestKeys.sign(reparse(manifest(2000)), TestKeys.SEED);
        AppUpdate.Offer o = AppUpdate.check(json, TestKeys.trusted(), "stable", "litert2", "release", 2);
        File ok = new File(tmp.getRoot(), "ok.apk");
        long[] seen = {0};
        AppUpdate.download(new ByteArrayInputStream(APK), ok, o, n -> seen[0] = n);
        assertTrue(ok.isFile());
        assertEquals(APK.length, seen[0]);
        assertTrue(AppUpdate.matches(ok, o));

        File bad = new File(tmp.getRoot(), "bad.apk");
        byte[] evil = APK.clone();
        evil[3] ^= 1;
        try {
            AppUpdate.download(new ByteArrayInputStream(evil), bad, o, null);
            fail("tampered APK accepted");
        } catch (AppUpdate.UpdateException expected) {
            assertFalse(bad.exists());
            assertFalse(new File(bad.getPath() + ".part").exists());
        }
        File longer = new File(tmp.getRoot(), "long.apk");
        try {
            AppUpdate.download(new ByteArrayInputStream((new String(APK, StandardCharsets.UTF_8) + "extra").getBytes(StandardCharsets.UTF_8)), longer, o, null);
            fail("oversized APK accepted");
        } catch (AppUpdate.UpdateException expected) {
            assertFalse(longer.exists());
        }
        // changed on disk after the download: refused before the installer sees it
        java.nio.file.Files.write(ok.toPath(), evil);
        assertFalse(AppUpdate.matches(ok, o));
    }
}
