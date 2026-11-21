// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.model;

import static org.junit.Assert.assertArrayEquals;
import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import dev.kinherd.app.trust.TestKeys;

import org.json.JSONObject;
import org.junit.After;
import org.junit.Before;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;

import java.io.File;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.util.HashMap;
import java.util.Map;

import mockwebserver3.Dispatcher;
import mockwebserver3.MockResponse;
import mockwebserver3.MockWebServer;
import mockwebserver3.RecordedRequest;
import okhttp3.OkHttpClient;
import okio.Buffer;

/** Package download from a fake hub: signature and hash checks, ETags, atomic replacement, crash recovery. */
public class PackageInstallerTest {
    static final String TOKEN = "t".repeat(40);
    @Rule public TemporaryFolder tmp = new TemporaryFolder();

    final MockWebServer hub = new MockWebServer();
    final Map<String, byte[]> files = new HashMap<>();
    final Map<String, String> etags = new HashMap<>();
    File root;

    static final byte[] MODEL = "not really a tflite model, but bytes".getBytes(StandardCharsets.UTF_8);
    static final byte[] LABELS = "cat\ndog\n".getBytes(StandardCharsets.UTF_8);

    static String manifest(String version, byte[] model) throws Exception {
        return new JSONObject().put("schema", 1).put("id", "effnet").put("version", version).put("task", "image-classification")
                .put("file", "model.tflite").put("sha256", Hashing.sha256Hex(model)).put("runtime", "litert")
                .put("accelerators", new org.json.JSONArray().put("npu").put("cpu"))
                .put("input", new JSONObject("{\"kind\":\"image\",\"size\":224,\"preprocess\":\"center-crop\",\"layout\":\"NHWC\",\"dtype\":\"uint8\"}"))
                .put("output", new JSONObject().put("kind", "labels").put("labels", "labels.txt").put("labelsSha256", Hashing.sha256Hex(LABELS)))
                .put("memoryMB", 40).toString();
    }

    void publish(String version, String manifestJson, byte[] model, byte[] labels) {
        String p = "/v1/packages/effnet/" + version + "/";
        files.put(p + "manifest.json", manifestJson.getBytes(StandardCharsets.UTF_8));
        files.put(p + "model.tflite", model);
        files.put(p + "labels.txt", labels);
        for (String k : new String[]{"manifest.json", "model.tflite", "labels.txt"}) etags.put(p + k, Hashing.sha256Hex(files.get(p + k)));
    }

    @Before public void setUp() throws Exception {
        root = tmp.newFolder("models");
        hub.setDispatcher(new Dispatcher() {
            @Override public MockResponse dispatch(RecordedRequest r) {
                if (!("Bearer " + TOKEN).equals(r.getHeaders().get("Authorization"))) return new MockResponse.Builder().code(401).build();
                String path = r.getUrl().encodedPath();
                byte[] b = files.get(path);
                if (b == null) return new MockResponse.Builder().code(404).build();
                return new MockResponse.Builder().code(200).addHeader("ETag", "\"" + etags.get(path) + "\"").body(new Buffer().write(b)).build();
            }
        });
        hub.start();
    }

    @After public void tearDown() throws Exception { hub.close(); }

    PackageInstaller installer(String token) {
        return new PackageInstaller(new OkHttpClient(), hub.url("/").toString().replaceAll("/$", ""), token, root, TestKeys.trusted());
    }

    @Test public void installsSignedPackageAtomically() throws Exception {
        publish("1", TestKeys.sign(manifest("1", MODEL)), MODEL, LABELS);
        PackageInstaller.Result r = installer(TOKEN).install("effnet", "1");
        assertTrue(r.changed);
        File dir = new File(root, "effnet");
        assertArrayEquals(MODEL, Files.readAllBytes(new File(dir, "model.tflite").toPath()));
        assertArrayEquals(LABELS, Files.readAllBytes(new File(dir, "labels.txt").toPath()));
        assertTrue(new File(dir, Sha256Verifier.STAMP).isFile());
        String[] left = root.list();
        assertEquals(1, left.length); // no staging or old directories left behind
        ModelPackage pkg = new ModelRegistry(PackageVerifier.all(new Sha256Verifier(), new SignatureVerifier(true, TestKeys.trusted()))).load(dir);
        assertEquals("effnet", pkg.id());
        assertEquals(java.util.List.of("cat", "dog"), pkg.labels());
        // same signed manifest again: nothing downloaded beyond the manifest
        int before = hub.getRequestCount();
        assertFalse(installer(TOKEN).install("effnet", "1").changed);
        assertEquals(before + 1, hub.getRequestCount());
    }

    @Test public void replacesAnOlderVersion() throws Exception {
        publish("1", TestKeys.sign(manifest("1", MODEL)), MODEL, LABELS);
        installer(TOKEN).install("effnet", "1");
        byte[] v2 = "version two".getBytes(StandardCharsets.UTF_8);
        publish("2", TestKeys.sign(manifest("2", v2)), v2, LABELS);
        assertTrue(installer(TOKEN).install("effnet", "2").changed);
        assertArrayEquals(v2, Files.readAllBytes(new File(root, "effnet/model.tflite").toPath()));
        assertEquals(1, root.list().length);
    }

    @Test public void refusesUnsignedTamperedOrCorruptPackages() throws Exception {
        publish("1", manifest("1", MODEL), MODEL, LABELS);
        expectFailure("not signed");
        publish("1", TestKeys.sign(manifest("1", MODEL)).replace("\"memoryMB\":40", "\"memoryMB\":4"), MODEL, LABELS);
        expectFailure("does not verify");
        publish("1", TestKeys.sign(manifest("1", MODEL)), "corrupted".getBytes(StandardCharsets.UTF_8), LABELS);
        etags.put("/v1/packages/effnet/1/model.tflite", Hashing.sha256Hex("corrupted".getBytes(StandardCharsets.UTF_8)));
        expectFailure("sha256 mismatch");
        publish("1", TestKeys.sign(manifest("1", MODEL)), MODEL, "cat\nwolf\n".getBytes(StandardCharsets.UTF_8));
        expectFailure("labels.txt");
        publish("1", TestKeys.sign(manifest("1", MODEL)), MODEL, LABELS);
        etags.put("/v1/packages/effnet/1/model.tflite", "0".repeat(64));
        expectFailure("ETag");
        assertFalse(new File(root, "effnet").exists());
        assertEquals(0, root.list().length); // staging cleaned up every time
    }

    @Test public void labelsMustBeCoveredByTheSignature() throws Exception {
        // labels hash only in files[] (no output.labelsSha256): accepted, verified against that signed entry
        JSONObject viaFiles = new JSONObject(manifest("1", MODEL));
        viaFiles.getJSONObject("output").remove("labelsSha256");
        viaFiles.put("files", new org.json.JSONArray().put(new JSONObject().put("name", "labels.txt").put("sha256", Hashing.sha256Hex(LABELS))));
        publish("1", TestKeys.sign(viaFiles.toString()), MODEL, LABELS);
        assertTrue(installer(TOKEN).install("effnet", "1").changed);
        // no signed hash for the labels at all: refused even though the hub's ETag matches the file
        JSONObject unsigned = new JSONObject(manifest("2", MODEL));
        unsigned.getJSONObject("output").remove("labelsSha256");
        publish("2", TestKeys.sign(unsigned.toString()), MODEL, LABELS);
        try {
            installer(TOKEN).install("effnet", "2");
            fail("labels without a signed hash must be refused");
        } catch (PackageInstaller.InstallException e) {
            assertTrue(e.getMessage(), e.getMessage().contains("not covered by the signed manifest"));
        }
    }

    @Test public void hubErrorsAreReported() throws Exception {
        try { installer(TOKEN).install("effnet", "9"); fail(); }
        catch (PackageInstaller.InstallException e) { assertTrue(e.getMessage().contains("404")); }
        publish("1", TestKeys.sign(manifest("1", MODEL)), MODEL, LABELS);
        try { installer("x".repeat(40)).install("effnet", "1"); fail(); }
        catch (PackageInstaller.InstallException e) { assertTrue(e.getMessage().contains("token refused")); }
        publish("1", TestKeys.sign(manifest("2", MODEL)), MODEL, LABELS);
        try { installer(TOKEN).install("effnet", "1"); fail(); }
        catch (PackageInstaller.InstallException e) { assertTrue(e.getMessage().contains("expected effnet v1")); }
    }

    @Test public void recoverRestoresAPackageMovedAsideAndDropsStaging() throws Exception {
        File old = new File(root, ".old-effnet-123");
        assertTrue(new File(old, "x").mkdirs());
        assertTrue(new File(root, ".staging-effnet-9/effnet").mkdirs());
        PackageInstaller.recover(root);
        assertTrue(new File(root, "effnet/x").isDirectory());
        assertEquals(1, root.list().length);
        assertEquals("ab".repeat(32), PackageInstaller.etag("W/\"" + "AB".repeat(32) + "\""));
        assertEquals(null, PackageInstaller.etag("\"v1\""));
    }

    private void expectFailure(String why) {
        try { installer(TOKEN).install("effnet", "1"); fail("installed"); }
        catch (PackageInstaller.InstallException e) { assertTrue(e.getMessage(), e.getMessage().contains(why)); }
    }
}
